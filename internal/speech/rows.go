package speech

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Kinds of row a speech service lists.
const (
	// KindSpeech is a model that speaks text.
	KindSpeech = "speech"
	// KindTranscription is a model that turns a recording into text.
	KindTranscription = "transcription"
	// KindRealtime is a model that transcribes speech while it is spoken.
	KindRealtime = "realtime"
	// KindVoice is a voice that a speech model speaks with.
	KindVoice = "voice"
	// KindWake is a wake word or keyword spotting model.
	KindWake = "wake"
	// KindFile is a file a local engine downloads, such as model weights.
	KindFile = "file"
)

// Row is one model, voice or downloadable file that a speech service offers, with every fact the service states about it. The model facts
// shared with chat providers are in Facts: ID, Title, Kind, Voices, Price, Rank, Default, Deprecated, Released, Refused and Extra.
type Row struct {
	provider.Facts
	// Languages lists the languages it speaks or hears, as the service writes them.
	Languages []string `json:"languages,omitempty"`
	Gender    string   `json:"gender,omitempty"`
	Styles    []string `json:"styles,omitempty"`
	// About is the service's own description.
	About   string `json:"about,omitempty"`
	Preview string `json:"preview,omitempty"`
	// Rate is the sample rate of the audio it writes, 0 when not stated.
	Rate int `json:"rate,omitempty"`
	// Chars is the text cap of one speech request, in characters.
	Chars int `json:"chars,omitempty"`
	// Bytes and Seconds are the cap of one upload to transcribe.
	Bytes   int64   `json:"bytes,omitempty"`
	Seconds float64 `json:"seconds,omitempty"`
	// Prompt is the part of a transcription prompt the model reads, in characters from its end.
	Prompt int `json:"prompt,omitempty"`
	// Fields maps a request field the model accepts to the values the service lists for it, empty when it lists none.
	Fields map[string][]string `json:"fields,omitempty"`
	// Size, SHA256 and URL describe the download of a file: its bytes, its digest and the address it is fetched from.
	Size   int64  `json:"size,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
	URL    string `json:"url,omitempty"`
}

// FileRow returns the row of a file that a Hugging Face repository or a GitHub release lists.
func FileRow(file listing.File) Row {
	row := Row{Size: file.Size, SHA256: file.SHA256, URL: file.URL}
	row.ID, row.Kind, row.Repo, row.Released = file.Name, KindFile, file.Repo, file.Updated
	return row
}

// Asset returns the download of a file row, checked by the digest its listing states.
func (r Row) Asset() Asset {
	return Asset{Name: path.Base(r.ID), URL: r.URL, SHA256: r.SHA256, Size: r.Size}
}

// Fill copies into r every fact that r does not state and other does.
func (r *Row) Fill(other Row) {
	r.Facts.Fill(other.Facts)
	if len(r.Languages) == 0 {
		r.Languages = other.Languages
	}
	if len(r.Styles) == 0 {
		r.Styles = other.Styles
	}
	r.Gender, r.About, r.Preview = cmp.Or(r.Gender, other.Gender), cmp.Or(r.About, other.About), cmp.Or(r.Preview, other.Preview)
	r.Rate, r.Chars, r.Prompt = cmp.Or(r.Rate, other.Rate), cmp.Or(r.Chars, other.Chars), cmp.Or(r.Prompt, other.Prompt)
	r.Bytes, r.Seconds, r.Size = cmp.Or(r.Bytes, other.Bytes), cmp.Or(r.Seconds, other.Seconds), cmp.Or(r.Size, other.Size)
	r.SHA256, r.URL = cmp.Or(r.SHA256, other.SHA256), cmp.Or(r.URL, other.URL)
	for field, values := range other.Fields {
		if _, stated := r.Fields[field]; !stated {
			if r.Fields == nil {
				r.Fields = map[string][]string{}
			}
			r.Fields[field] = values
		}
	}
}

// Speaks reports whether the row fits the language: the row states no languages, or one of them is the language or shares its primary
// subtag. An empty language fits every row.
func (r Row) Speaks(language string) bool {
	language = strings.ToLower(strings.TrimSpace(language))
	if language == "" || len(r.Languages) == 0 {
		return true
	}
	primary := func(code string) string {
		code = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(code), "_", "-"))
		before, _, _ := strings.Cut(code, "-")
		return before
	}
	for _, stated := range r.Languages {
		if strings.EqualFold(stated, language) || primary(stated) == primary(language) {
			return true
		}
	}
	return false
}

// Is reports whether the row is of the kind. A row whose kind is not stated fits every kind.
func (r Row) Is(kind string) bool {
	return r.Kind == "" || strings.EqualFold(r.Kind, kind)
}

// Describe returns what a picker says of the row beside its id: its title when it differs from the id, its languages, gender, styles,
// rate, size, text cap, price and the service's description.
func (r Row) Describe() string {
	var parts []string
	if len(r.Languages) > 0 {
		shown := r.Languages
		if len(shown) > 6 {
			shown = append(slices.Clone(shown[:6]), "+"+strconv.Itoa(len(r.Languages)-6))
		}
		parts = append(parts, strings.Join(shown, ", "))
	}
	if gender := strings.TrimSpace(r.Gender); gender != "" {
		parts = append(parts, strings.ToLower(gender))
	}
	if len(r.Styles) > 0 {
		parts = append(parts, strings.Join(r.Styles, ", "))
	}
	if r.Rate > 0 {
		parts = append(parts, strconv.FormatFloat(float64(r.Rate)/1000, 'f', -1, 64)+" kHz")
	}
	if r.Size > 0 {
		parts = append(parts, strs.Size(float64(r.Size)))
	}
	if r.Chars > 0 {
		parts = append(parts, strconv.Itoa(r.Chars)+" characters per request")
	}
	if r.Deprecated {
		parts = append(parts, "deprecated")
	}
	if about := strs.Line(r.About); about != "" {
		parts = append(parts, strs.Fit(about, 160, "..."))
	}
	return strings.Join(parts, " · ")
}

// Pick returns the row as one value of a setting's list.
func (r Row) Pick() Pick {
	title := ""
	if r.Title != "" && r.Title != r.ID {
		title = r.Title
	}
	return Pick{Value: r.ID, Title: title, About: r.Describe()}
}

// Offered returns the values of a setting read from a service's listing when the list is opened. The rows that fit are offered in the
// service's order, those it marks deprecated after the rest. fits nil offers every row.
func Offered(setting string, list func(ctx context.Context, job *Job) ([]Row, error), fits func(Row) bool) Choices {
	return Choices{Setting: setting, List: func(ctx context.Context, job *Job) ([]Pick, error) {
		rows, err := list(ctx, job)
		var picks, late []Pick
		for _, row := range rows {
			if row.ID == "" || row.Hidden || fits != nil && !fits(row) {
				continue
			}
			if row.Deprecated {
				late = append(late, row.Pick())
				continue
			}
			picks = append(picks, row.Pick())
		}
		picks = append(picks, late...)
		if len(picks) > 0 {
			return picks, nil
		}
		if err != nil {
			return nil, err
		}
		return nil, errors.New("The service lists none that fits.")
	}}
}

// First returns the first row that fits, in the service's order: rows it marks as its default first, then rows that are not deprecated,
// then the rest. fits nil fits every row.
func First(rows []Row, fits func(Row) bool) (Row, bool) {
	ok := func(row Row) bool { return row.ID != "" && !row.Hidden && (fits == nil || fits(row)) }
	for _, pass := range []func(Row) bool{
		func(row Row) bool { return row.Default && !row.Deprecated },
		func(row Row) bool { return !row.Deprecated },
		func(Row) bool { return true },
	} {
		for _, row := range rows {
			if ok(row) && pass(row) {
				return row, true
			}
		}
	}
	return Row{}, false
}

// Find returns the row with the id, matched exactly and then without regard to case.
func Find(rows []Row, id string) (Row, bool) {
	for _, row := range rows {
		if row.ID == id {
			return row, true
		}
	}
	for _, row := range rows {
		if strings.EqualFold(row.ID, id) {
			return row, true
		}
	}
	return Row{}, false
}

// IDs returns the ids of the rows, in order.
func IDs(rows []Row) []string {
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	return ids
}

// List names one list that a speech service offers and how to read it.
type List struct {
	// Service is the name of the voice, recognizer or wake engine the list belongs to.
	Service string
	// Name tells the service's lists apart, such as voices, speech or transcription.
	Name string
	// Source is what the list depends on besides the service, such as the address and the key it is read with. Only a digest is kept.
	Source []string
	// Read asks the service for the list. An unexpected reply shape is logged and gives an error, never a guess. nil for a service that
	// has no listing endpoint: its list is what its refusals taught.
	Read func(ctx context.Context) ([]Row, error)
	// Fresh is how long a read stands before the service is asked again, a day when zero.
	Fresh time.Duration
}

func (l List) key() string { return listing.Key(l.Service, l.Name, l.Source...) }

// rowStore keeps the speech services' lists in the profile's cache folder.
var rowStore = &listing.Store[Row]{File: "speech_listings.json"}

// learnedRows keeps what the speech services' refusals taught about each model.
var learnedRows = listing.Learned[Row]{File: "speech_learned.json"}

// Rows returns the list: a copy kept on disk while it is fresh, otherwise a new read of the service, which is then kept. A read that fails
// leaves the kept copy in use. refresh asks the service now.
func (j *Job) Rows(ctx context.Context, l List, refresh bool) ([]Row, error) {
	return rowStore.Get(ctx, j.Config, l.key(), l.Fresh, refresh, l.Read)
}

// Taught keeps the values that a refusal listed as accepted as the service's list, each with what the kept list already stated of it.
func (j *Job) Taught(l List, kind string, values []string) {
	if len(values) == 0 {
		return
	}
	old, _, _ := rowStore.Kept(j.Config, l.key())
	rows := make([]Row, 0, len(values))
	for _, value := range values {
		row, ok := Find(old, value)
		if !ok {
			row = Row{}
			row.ID, row.Kind = value, kind
		}
		rows = append(rows, row)
	}
	rowStore.Put(j.Config, l.key(), rows, l.Read == nil)
}

// Learned returns what the service's replies and refusals taught about the model on this profile.
func (j *Job) Learned(service, model string) Row {
	return learnedRows.Get(j.Config, service+"\x00"+model)
}

// Learn records what a reply or a refusal of the service taught about the model. change gets what was learned so far and edits it.
func (j *Job) Learn(service, model string, change func(learned *Row)) {
	learnedRows.Update(j.Config, service+"\x00"+model, func(learned *Row) {
		learned.ID = model
		change(learned)
	})
}

// Facts returns what is known of the model: what the service's refusals taught first, then what its list states.
func (j *Job) Facts(ctx context.Context, l List, model string) Row {
	row := j.Learned(l.Service, model)
	if rows, err := j.Rows(ctx, l, false); err == nil {
		if listed, ok := Find(rows, model); ok {
			row.Fill(listed)
		}
	}
	row.ID = model
	return row
}

// Choose returns the setting's value, otherwise the id of the first row of the list that fits the request, in the service's order. With an
// empty setting and no row that fits, the error says so plainly and names the setting to fill.
func (j *Job) Choose(ctx context.Context, setting string, l List, fits func(Row) bool, what string) (string, error) {
	if value := j.Text(setting, ""); value != "" {
		return value, nil
	}
	rows, err := j.Rows(ctx, l, false)
	if row, ok := First(rows, fits); ok {
		return row.ID, nil
	}
	title := setting
	if _, declared, ok := j.Config.Setting(setting); ok && declared.Title != "" {
		title = declared.Title + " (" + setting + ")"
	}
	switch {
	case errors.Is(err, listing.ErrNone):
		return "", Misconfigured(fmt.Sprintf("No %s is set, and %s does not publish a list of them. Set %s.", what, l.Service, title))
	case err != nil:
		return "", Misconfigured(fmt.Sprintf("No %s is set, and the %s list could not be read: %v. Set %s.", what, l.Service, err, title))
	}
	return "", Misconfigured(fmt.Sprintf("No %s is set, and %s lists none that fits. Set %s.", what, l.Service, title))
}

// Refusal reads a service's refusal from the error of a request: an OpenAI style API error, or a failed reply. ok is false for any other
// error.
func Refusal(err error) (listing.Refusal, bool) {
	if refused, ok := errors.AsType[*APIError](err); ok {
		body := Text(refused.Body)
		if object, isObject := refused.Body.(map[string]any); isObject {
			if _, wrapped := object["error"]; !wrapped {
				body = Text(map[string]any{"error": object})
			}
		}
		return listing.Read(refused.Status, body), true
	}
	if failed, ok := errors.AsType[*StatusError](err); ok {
		return listing.Read(failed.Status, failed.Body), true
	}
	return listing.Refusal{}, false
}

// Context returns the context of the request the job is for, the background for a job of no request.
func (j *Job) Context() context.Context { return j.context() }
