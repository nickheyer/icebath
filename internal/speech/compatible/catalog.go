// Package compatible holds what speech plugins share for services that speak the OpenAI-compatible audio wire: the model catalog that
// lists, chooses and learns from refusals, the routes a client calls such a service by itself, and the transcription client. What a
// helper reads from a plugin's own settings is passed in by that plugin.
package compatible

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

	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/speech/listing"
)

// Keyless is the stand-in key sent to private-network servers that need no key; it never reaches a client.
const Keyless = "not-needed"

// Tries bounds how many models one call tries when the service refuses the chosen one. Every refusal is kept, so a later call goes on
// from the models no call refused.
const Tries = 6

// Catalog queries GET {base}/models for an OpenAI-compatible audio service and caches learned model capabilities and refusals.
type Catalog struct {
	// Service is the name of the voice or recognizer that owns the listing.
	Service string
	// Base is the API base URL and Key is the bearer token (Keyless for private-network servers).
	Base, Key string
	// Query is an optional query string appended to the models endpoint URL.
	Query string
	// Headers are additional HTTP headers sent when fetching the model list.
	Headers map[string]string
	// KeyAdvice is added to the error when the service refuses who a request is from (HTTP 401 or 403): which key to set so the
	// service is sent one. Empty adds nothing.
	KeyAdvice string
	// Read extracts provider-specific metadata from a model JSON object into row.
	Read func(item map[string]any, row *speech.Row)
	// Stated restricts offerings to models with an explicit kind; when false, untyped models are offered for all kinds until rejected,
	// except live voice, which needs positive evidence.
	Stated bool
}

// Ask describes model selection criteria for a Catalog.
type Ask struct {
	// Setting is the config key, Kind is the required capability, and What is the human-readable label for errors.
	Setting, Kind, What string
	// Start specifies an initial model override before falling back to Setting or offered models.
	Start string
	// Fits filters candidate model rows (for example by language); nil accepts all matching rows.
	Fits func(speech.Row) bool
	// Most bounds how many models one call tries, Tries when zero.
	Most int
}

// Cached outcomes for a model and request kind.
const (
	served  = "served"
	refused = "refused"
)

// verdicts caches per-service model outcomes by endpoint and request kind.
var verdicts = listing.Learned[map[string]string]{File: "speech_model_kinds.json"}

// Root returns the catalog base URL without a trailing slash.
func (c Catalog) Root() string {
	return strings.TrimRight(strings.TrimSpace(c.Base), "/")
}

// Bearer returns the catalog key, or empty for private servers that need none.
func (c Catalog) Bearer() string {
	if c.Key == Keyless {
		return ""
	}
	return c.Key
}

func (c Catalog) address() string {
	return c.Root() + "/models" + c.Query
}

// Site returns the cache key identifying this service and base URL.
func (c Catalog) Site() string {
	return c.Service + " " + c.Root()
}

func (c Catalog) verdictKey() string { return listing.Key(c.Service, "kinds", c.address()) }

// List returns a cached speech.List backed by GET {base}/models.
func (c Catalog) List(job *speech.Job) speech.List {
	key := c.Bearer()
	return speech.List{Service: c.Service, Name: "models", Source: []string{c.address(), key}, Read: func(ctx context.Context) ([]speech.Row, error) {
		address := c.address()
		headers := map[string]string{"Accept": "application/json"}
		maps.Copy(headers, c.Headers)
		if key != "" {
			headers["Authorization"] = "Bearer " + key
		}
		reply, err := listing.Get(ctx, job.Config.Getenv, address, headers)
		if err != nil {
			return nil, speech.Unkeyed(err, c.KeyAdvice)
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

// listedItems extracts the model array from a bare JSON array or a "data" or "models" field.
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

// Taught returns the persisted list of accepted models learned from error responses for kind.
func (c Catalog) Taught(kind string) speech.List {
	return speech.List{Service: c.Service, Name: kind + " taught", Source: []string{c.address()}}
}

// untyped reports whether row states neither a kind nor its modalities.
func untyped(row speech.Row) bool {
	return row.Kind == "" && len(row.Inputs) == 0 && len(row.Outputs) == 0
}

// fits reports whether row supports the requested kind based on its metadata. A model that states nothing is offered for any kind until
// refused, unless the catalog is Stated or the kind is live voice: a live session is only opened with a model some evidence backs.
func (c Catalog) fits(row speech.Row, kind string) bool {
	if row.Kind != "" {
		return row.Kind == kind || kind == speech.KindRealtime && row.Kind == speech.KindTranscription
	}
	if len(row.Inputs) > 0 || len(row.Outputs) > 0 {
		switch kind {
		case speech.KindSpeech:
			return slices.Contains(row.Outputs, "audio")
		case speech.KindLive:
			return slices.Contains(row.Inputs, "audio") && slices.Contains(row.Outputs, "audio")
		}
		return slices.Contains(row.Inputs, "audio") && (len(row.Outputs) == 0 || slices.Contains(row.Outputs, "text"))
	}
	return !c.Stated && kind != speech.KindLive
}

// Offer returns candidate models for kind ordered by priority: learned accepted models, previously working models, and remaining compatible
// models.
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

// Choices lists the models a person may pick for kind: the offered ones, then for live voice the listed models that state nothing and no
// session refused, since a person may know a model the service says nothing about. Only a model a person picks is tried on that word.
func (c Catalog) Choices(ctx context.Context, job *speech.Job, kind string) ([]speech.Row, error) {
	offered, err := c.Offer(ctx, job, kind)
	if kind != speech.KindLive {
		return offered, err
	}
	listed, failed := job.Rows(ctx, c.List(job), false)
	judged := verdicts.Get(job.Config, c.verdictKey())
	out := slices.Clone(offered)
	for _, row := range listed {
		if row.ID == "" || row.Hidden || !untyped(row) || judged[kind+"\x00"+row.ID] == refused {
			continue
		}
		if _, held := speech.Find(out, row.ID); !held {
			out = append(out, row)
		}
	}
	if len(out) > 0 {
		return out, nil
	}
	return nil, cmp.Or(err, failed)
}

// Choose selects a model from ask.Start, ask.Setting, or the first compatible offered model.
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

// Titled formats a setting title and key for user-facing error messages.
func Titled(job *speech.Job, setting string) string {
	if _, declared, ok := job.Config.Setting(setting); ok && declared.Title != "" {
		return declared.Title + " (" + setting + ")"
	}
	return setting
}

// verdict returns the cached outcome for model and kind, or "" if unknown.
func (c Catalog) verdict(job *speech.Job, kind, model string) string {
	return verdicts.Get(job.Config, c.verdictKey())[kind+"\x00"+model]
}

// judge records the outcome for model and kind.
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

// Worked marks model as working for kind.
func (c Catalog) Worked(job *speech.Job, kind, model string) { c.judge(job, kind, model, served) }

// Concerns reports whether refusal applies to the given request field name.
func Concerns(refusal listing.Refusal, field string) bool {
	if refusal.Field != "" {
		name := refusal.Field[strings.LastIndex(refusal.Field, ".")+1:]
		return strings.EqualFold(strings.TrimSuffix(name, "[]"), field)
	}
	return refusal.Names(field)
}

// Refused checks whether err is a model rejection, caching accepted alternatives or marking model as rejected for kind.
func (c Catalog) Refused(job *speech.Job, kind, model string, err error) bool {
	refusal, ok := speech.Refusal(err)
	return ok && c.RefusedBy(job, kind, model, refusal)
}

// RefusedBy inspects a parsed refusal for a model rejection and updates cached model verdicts.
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

// Attempt runs try with the selected model, falling back through offered models on model rejection when no model is explicitly
// configured, and trying at most ask.Most models, Tries when zero.
func (c Catalog) Attempt(ctx context.Context, job *speech.Job, ask Ask, try func(model string) error) (string, error) {
	model, err := c.Choose(ctx, job, ask)
	if err != nil {
		return "", err
	}
	chosen := job.Text(ask.Setting, "") == ""
	most := cmp.Or(ask.Most, Tries)
	tried := map[string]bool{}
	for {
		tried[model] = true
		err := try(model)
		if err == nil {
			c.Worked(job, ask.Kind, model)
			return model, nil
		}
		if !c.Refused(job, ask.Kind, model, err) || !chosen || len(tried) >= most {
			return model, err
		}
		next, cerr := c.Choose(ctx, job, Ask{Setting: ask.Setting, Kind: ask.Kind, What: ask.What, Fits: ask.Fits, Most: ask.Most})
		if cerr != nil || tried[next] {
			return model, err
		}
		log.Info().Msgf("%s rejected model %s for %s; trying %s", c.Service, model, ask.Kind, next)
		model = next
	}
}

// known reports whether model is already verified for kind.
func (c Catalog) known(ctx context.Context, job *speech.Job, kind, model string) bool {
	if c.verdict(job, kind, model) == served {
		return true
	}
	rows, _ := c.Offer(ctx, job, kind)
	row, ok := speech.Find(rows, model)
	return ok && row.Kind == kind
}

// Transcriber selects a transcription model, probing unverified auto-selected models with a 1-second silent WAV before uploading the
// recording.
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
				log.Debug().Err(err).Msg("Failed to create silent probe clip; skipping transcription model check")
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

// Proved selects a transcription model as Transcriber does and proves it when no request has yet, sending one second of silence, so a
// client that calls the service by itself never gets a model the service refuses.
func (c Catalog) Proved(ctx context.Context, job *speech.Job, client speech.OpenAI, ask Ask) (string, error) {
	model, err := c.Transcriber(ctx, job, client, ask)
	if err != nil || c.known(ctx, job, speech.KindTranscription, model) {
		return model, err
	}
	probe, err := silence(job.Scratch())
	if err != nil {
		return "", err
	}
	defer os.Remove(probe)
	if _, err := client.Transcription(ctx, probe, [][2]string{{"model", model}, {"response_format", "json"}}); err != nil {
		c.Refused(job, speech.KindTranscription, model, err)
		return "", err
	}
	c.Worked(job, speech.KindTranscription, model)
	return model, nil
}

// silence creates a 1-second silent 16 kHz mono WAV file in folder and returns its path.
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
