package service

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
)

// keyless is the key sent to a server on a private address, which does not need a key.
const keyless = "not-needed"

// Catalog is the model listing of an OpenAI style audio service at one address, read with GET {base}/models. It keeps what the service's
// replies and refusals taught about which models serve speech, transcription and live transcription.
type Catalog struct {
	// Service is the name of the voice or recognizer that owns the listing.
	Service string
	// Base is the API address for reading the listing, and Key is the key sent with the read. A server on a private address gets an
	// empty Key.
	Base, Key string
	// Query is added to the listing address, such as a sort order that the service offers.
	Query string
	// Headers are sent with the listing request beside the key.
	Headers map[string]string
	// Read takes from one listed item the facts that only this service's listing states. It is nil when the generic facts are all.
	Read func(item map[string]any, row *speech.Row)
	// Stated offers only the rows with a kind stated in the listing. Without it, a row without a stated kind is offered for every kind until
	// the service refuses it.
	Stated bool
}

// Ask is one choice of a model from a Catalog.
type Ask struct {
	// Setting is the user's model setting. Kind is the kind of model that the request needs, and What is the model's name in a message.
	Setting, Kind, What string
	// Start is the model to try first. It is empty to start with the setting's model, otherwise the first model offered.
	Start string
	// Fits reports whether a row fits the request, for example its language. It is nil when every row with the kind fits.
	Fits func(speech.Row) bool
}

// Verdicts that a service gave a model for a kind of request.
const (
	served  = "served"
	refused = "refused"
)

// verdicts keeps, per service and address, which models served or were refused for each kind of request.
var verdicts = listing.Learned[map[string]string]{File: "speech_model_kinds.json"}

func (c Catalog) address() string {
	return strings.TrimRight(cmp.Or(strings.TrimSpace(c.Base), speech.OpenAIBase), "/") + "/models" + c.Query
}

// Site returns the key for facts learned about the models at this address.
func (c Catalog) Site() string {
	return c.Service + " " + strings.TrimRight(cmp.Or(strings.TrimSpace(c.Base), speech.OpenAIBase), "/")
}

func (c Catalog) verdictKey() string { return listing.Key(c.Service, "kinds", c.address()) }

// List returns the service's listing in a speech list, cached in the profile's cache folder.
func (c Catalog) List(job *speech.Job) speech.List {
	key := c.Key
	if key == keyless {
		key = ""
	}
	return speech.List{Service: c.Service, Name: "models", Source: []string{c.address(), key}, Read: func(ctx context.Context) ([]speech.Row, error) {
		address := c.address()
		headers := map[string]string{"Accept": "application/json"}
		maps.Copy(headers, c.Headers)
		if key != "" {
			headers["Authorization"] = "Bearer " + key
		}
		reply, err := listing.Get(ctx, job.Config.Getenv, address, headers)
		if err != nil {
			return nil, err
		}
		items, ok := listedItems(reply)
		if !ok {
			return nil, listing.Unexpected(c.Service, address, reply)
		}
		rows := make([]speech.Row, 0, len(items))
		for _, raw := range items {
			item, _ := raw.(map[string]any)
			if item == nil {
				continue
			}
			facts, ok := models.Listed(item)
			if !ok {
				continue
			}
			row := speech.Row{Facts: facts}
			if active, stated := item["active"].(bool); stated && !active {
				row.Hidden = true
			}
			if c.Read != nil {
				c.Read(item, &row)
			}
			rows = append(rows, row)
		}
		return rows, nil
	}}
}

// listedItems returns a models reply's items: a bare array, or the array under data or models.
func listedItems(reply any) ([]any, bool) {
	switch v := reply.(type) {
	case []any:
		return v, true
	case map[string]any:
		for _, key := range []string{"data", "models"} {
			if items, ok := v[key].([]any); ok {
				return items, true
			}
		}
	}
	return nil, false
}

// Taught returns the list of the models that the service's refusals listed as accepted for the kind. The service publishes it nowhere
// else, so it has no reader.
func (c Catalog) Taught(kind string) speech.List {
	return speech.List{Service: c.Service, Name: kind + " taught", Source: []string{c.address()}}
}

// fits reports whether a listed row can serve the kind, based on the listing's facts for the row.
func (c Catalog) fits(row speech.Row, kind string) bool {
	if row.Kind != "" {
		return row.Kind == kind || kind == speech.KindRealtime && row.Kind == speech.KindTranscription
	}
	if len(row.Inputs) > 0 || len(row.Outputs) > 0 {
		if kind == speech.KindSpeech {
			return slices.Contains(row.Outputs, "audio")
		}
		return slices.Contains(row.Inputs, "audio") && (len(row.Outputs) == 0 || slices.Contains(row.Outputs, "text"))
	}
	return !c.Stated
}

// Offer returns the models that can serve the kind, in the order to try them: the models a refusal listed as accepted, then the listed
// models that served the kind before, then the other listed models that fit the kind and were not refused for it.
func (c Catalog) Offer(ctx context.Context, job *speech.Job, kind string) ([]speech.Row, error) {
	taught, _ := job.Rows(ctx, c.Taught(kind), false)
	listed, err := job.Rows(ctx, c.List(job), false)
	judged := verdicts.Get(job.Config, c.verdictKey())
	seen := map[string]bool{}
	var first, proven, rest []speech.Row
	for _, row := range taught {
		if row.ID != "" && !seen[row.ID] && judged[kind+"\x00"+row.ID] != refused {
			seen[row.ID] = true
			row.Kind = cmp.Or(row.Kind, kind)
			first = append(first, row)
		}
	}
	for _, row := range listed {
		if row.ID == "" || row.Hidden || seen[row.ID] {
			continue
		}
		seen[row.ID] = true
		switch verdict := judged[kind+"\x00"+row.ID]; {
		case verdict == refused:
		case verdict == served:
			proven = append(proven, row)
		case c.fits(row, kind):
			rest = append(rest, row)
		}
	}
	offered := append(append(first, proven...), rest...)
	if len(offered) > 0 {
		return offered, nil
	}
	if err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("%s does not list a model for this", c.Service)
}

// Choose returns the model to use: the ask's start, then the setting's model, then the first model offered for the kind that fits.
func (c Catalog) Choose(ctx context.Context, job *speech.Job, ask Ask) (string, error) {
	if model := cmp.Or(strings.TrimSpace(ask.Start), job.Text(ask.Setting, "")); model != "" {
		return model, nil
	}
	rows, err := c.Offer(ctx, job, ask.Kind)
	if row, ok := speech.First(rows, ask.Fits); ok {
		return row.ID, nil
	}
	title := Titled(job, ask.Setting)
	if err != nil {
		return "", speech.Misconfigured(fmt.Sprintf("No %s is set, and the %s model list could not be read: %v. Set %s.", ask.What, c.Service, err, title))
	}
	return "", speech.Misconfigured(fmt.Sprintf("No %s is set, and %s does not list a %s that fits. Set %s.", ask.What, c.Service, ask.What, title))
}

// Titled returns a setting's title with its key, for a message that tells the user to set it.
func Titled(job *speech.Job, setting string) string {
	if _, declared, ok := job.Config.Setting(setting); ok && declared.Title != "" {
		return declared.Title + " (" + setting + ")"
	}
	return setting
}

// verdict returns what the service did with the model for the kind, empty when it was never sent.
func (c Catalog) verdict(job *speech.Job, kind, model string) string {
	return verdicts.Get(job.Config, c.verdictKey())[kind+"\x00"+model]
}

// judge records what the service did with the model for the kind.
func (c Catalog) judge(job *speech.Job, kind, model, verdict string) {
	if model == "" || c.verdict(job, kind, model) == verdict {
		return
	}
	verdicts.Update(job.Config, c.verdictKey(), func(judged *map[string]string) {
		if *judged == nil {
			*judged = map[string]string{}
		}
		(*judged)[kind+"\x00"+model] = verdict
	})
}

// Worked records that the service served the model for the kind.
func (c Catalog) Worked(job *speech.Job, kind, model string) { c.judge(job, kind, model, served) }

// Concerns reports whether a refusal is about the request field: the refusal's field, or the last part in a dotted field path, otherwise
// the field's name in the refusal's message.
func Concerns(refusal listing.Refusal, field string) bool {
	if refusal.Field != "" {
		name := refusal.Field[strings.LastIndex(refusal.Field, ".")+1:]
		return strings.EqualFold(strings.TrimSuffix(name, "[]"), field)
	}
	return refusal.Names(field)
}

// Refused reads a request's error for the model and kind. When the service refuses the model and lists the accepted models, they are saved
// as the service's models for the kind. When the refusal does not list any models, the model is marked as refused for the kind. It
// reports whether the error refused the model.
func (c Catalog) Refused(job *speech.Job, kind, model string, err error) bool {
	refusal, ok := speech.Refusal(err)
	return ok && c.RefusedBy(job, kind, model, refusal)
}

// RefusedBy is Refused for a refusal that is already read.
func (c Catalog) RefusedBy(job *speech.Job, kind, model string, refusal listing.Refusal) bool {
	switch refusal.Status {
	case 400, 403, 404, 422:
	default:
		return false
	}
	if !Concerns(refusal, "model") {
		return false
	}
	if len(refusal.Accepted) > 0 {
		job.Taught(c.Taught(kind), kind, refusal.Accepted)
		if !slices.Contains(refusal.Accepted, model) {
			c.judge(job, kind, model, refused)
		}
		return true
	}
	if model == "" {
		return false
	}
	c.judge(job, kind, model, refused)
	return true
}

// Attempt runs try with the ask's chosen model. When the user did not set a model and the service refuses the model, the next offered
// model for the kind is tried. Every refusal is saved, so the next request starts with a model that the service serves. It returns the
// model used in the last try.
func (c Catalog) Attempt(ctx context.Context, job *speech.Job, ask Ask, try func(model string) error) (string, error) {
	model, err := c.Choose(ctx, job, ask)
	if err != nil {
		return "", err
	}
	chosen := job.Text(ask.Setting, "") == ""
	tried := map[string]bool{}
	for {
		tried[model] = true
		err := try(model)
		if err == nil {
			c.Worked(job, ask.Kind, model)
			return model, nil
		}
		if !c.Refused(job, ask.Kind, model, err) || !chosen {
			return model, err
		}
		next, cerr := c.Choose(ctx, job, Ask{Setting: ask.Setting, Kind: ask.Kind, What: ask.What, Fits: ask.Fits})
		if cerr != nil || tried[next] {
			return model, err
		}
		log.Info().Msgf("%s refused the model %s for %s, so the model %s is tried", c.Service, model, ask.Kind, next)
		model = next
	}
}

// known reports whether the model is known to serve the kind: it served before, or the service's listing or refusals state its kind.
func (c Catalog) known(ctx context.Context, job *speech.Job, kind, model string) bool {
	if c.verdict(job, kind, model) == served {
		return true
	}
	rows, _ := c.Offer(ctx, job, kind)
	row, ok := speech.Find(rows, model)
	return ok && row.Kind == kind
}

// Transcriber returns the transcription model. The call's model or the setting's model is used directly. In every other case, the first
// offered transcription model is used. A model without a known transcription record first gets one second of silence, so the recording is
// uploaded only after the service accepts the model.
func (c Catalog) Transcriber(ctx context.Context, job *speech.Job, client speech.OpenAI, ask Ask) (string, error) {
	ask.Kind = speech.KindTranscription
	if job.Text(ask.Setting, "") != "" {
		return c.Choose(ctx, job, ask)
	}
	probe := ""
	defer func() {
		if probe != "" {
			os.Remove(probe)
		}
	}()
	model, err := c.Attempt(ctx, job, ask, func(model string) error {
		if c.known(ctx, job, speech.KindTranscription, model) {
			return nil
		}
		if probe == "" {
			made, err := silence(job.Scratch())
			if err != nil {
				log.Debug().Err(err).Msg("A silent probe clip could not be written, so the transcription model is not checked before the upload")
				return err
			}
			probe = made
		}
		_, err := client.Transcription(ctx, probe, [][2]string{{"model", model}, {"response_format", "json"}})
		return err
	})
	switch {
	case model == "":
		return "", err
	case err != nil && c.verdict(job, speech.KindTranscription, model) == refused:
		return "", err
	}
	return model, nil
}

// silence writes one second of silent 16 kHz mono WAV into the folder and returns its path.
func silence(folder string) (string, error) {
	f, err := os.CreateTemp(folder, "icebath-probe-*.wav")
	if err != nil {
		return "", err
	}
	const rate, samples = 16000, 16000
	header := make([]byte, 44)
	copy(header[0:], "RIFF")
	binary.LittleEndian.PutUint32(header[4:], 36+samples*2)
	copy(header[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(header[16:], 16)
	binary.LittleEndian.PutUint16(header[20:], 1)
	binary.LittleEndian.PutUint16(header[22:], 1)
	binary.LittleEndian.PutUint32(header[24:], rate)
	binary.LittleEndian.PutUint32(header[28:], rate*2)
	binary.LittleEndian.PutUint16(header[32:], 2)
	binary.LittleEndian.PutUint16(header[34:], 16)
	copy(header[36:], "data")
	binary.LittleEndian.PutUint32(header[40:], samples*2)
	_, werr := f.Write(append(header, make([]byte, samples*2)...))
	if err := errors.Join(werr, f.Close()); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}
