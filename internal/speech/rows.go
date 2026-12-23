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

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/speech/listing"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Row kinds listed by speech services.
const (
	// KindSpeech is a text-to-speech model.
	KindSpeech = "speech"
	// KindTranscription is a speech-to-text transcription model.
	KindTranscription = "transcription"
	// KindRealtime is a streaming speech-to-text model.
	KindRealtime = "realtime"
	// KindVoice is a voice persona for a speech model.
	KindVoice = "voice"
	// KindWake is a wake-word or keyword-spotting model.
	KindWake = "wake"
	// KindFile is a downloadable asset file for a local engine (such as model weights).
	KindFile = "file"
)

// Row describes a model, voice, or downloadable file offered by a speech service.
// Common model fields are embedded from provider.Facts.
type Row struct {
	provider.Facts
	// Languages lists supported language tags reported by the service.
	Languages []string `json:"languages,omitempty"`
	Gender    string   `json:"gender,omitempty"`
	Styles    []string `json:"styles,omitempty"`
	// About is the service-provided description.
	About   string `json:"about,omitempty"`
	Preview string `json:"preview,omitempty"`
	// Rate is the output audio sample rate in Hz, or 0 if unspecified.
	Rate int `json:"rate,omitempty"`
	// Chars is the maximum input text length per request in characters.
	Chars int `json:"chars,omitempty"`
	// Bytes and Seconds are the upload limits for a transcription request.
	Bytes   int64   `json:"bytes,omitempty"`
	Seconds float64 `json:"seconds,omitempty"`
	// Prompt is the trailing prompt character limit accepted by the model.
	Prompt int `json:"prompt,omitempty"`
	// Fields maps accepted request fields to allowed values listed by the service, or empty if unspecified.
	Fields map[string][]string `json:"fields,omitempty"`
	// Size, SHA256, and URL describe downloadable file metadata.
	Size   int64  `json:"size,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
	URL    string `json:"url,omitempty"`
}

// FileRow builds a Row from a Hugging Face repository or GitHub release file.
func FileRow(file listing.File) Row {
	row := Row{Size: file.Size, SHA256: file.SHA256, URL: file.URL}
	row.ID, row.Kind, row.Repo, row.Released = file.Name, KindFile, file.Repo, file.Updated
	return row
}

// Asset converts a file row into a SHA-256-verified Asset download.
func (r Row) Asset() Asset {
	return Asset{Name: path.Base(r.ID), URL: r.URL, SHA256: r.SHA256, Size: r.Size}
}

// Fill copies missing fields from other into r.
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

// Speaks reports whether the row supports language (matching exact tag or primary subtag), or returns true if unrestricted.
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

// Is reports whether the row matches kind (or has no kind restriction).
func (r Row) Is(kind string) bool {
	return r.Kind == "" || strings.EqualFold(r.Kind, kind)
}

// Describe formats row metadata into a concise picker summary.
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

// Pick converts the row into a setting choice Pick.
func (r Row) Pick() Pick {
	title := ""
	if r.Title != "" && r.Title != r.ID {
		title = r.Title
	}
	return Pick{Value: r.ID, Title: title, About: r.Describe()}
}

// Offered builds a Choices provider from list, filtering by fits (nil includes all) and sorting deprecated rows last.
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
		return nil, errors.New("No matching entries returned by the service.")
	}}
}

// First returns the first row matching fits (prioritizing default, then non-deprecated, then remaining rows).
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

// Find returns the row matching id (exact match first, then case-insensitive).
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

// List defines a cached speech service catalog list and its refresh loader.
type List struct {
	// Service is the voice, recognizer, or wake engine name owning the list.
	Service string
	// Name distinguishes multiple lists under the same service (such as voices, speech, or transcription).
	Name string
	// Source inputs (such as endpoint URL and credential) hashed into the cache key.
	Source []string
	// Read fetches the list from the service; nil for services without a listing endpoint (populated from refusals).
	Read func(ctx context.Context) ([]Row, error)
	// Fresh specifies the cache TTL before refreshing (defaults to 24 hours when zero).
	Fresh time.Duration
}

func (l List) key() string { return listing.Key(l.Service, l.Name, l.Source...) }

// rowStore caches speech service listings in the profile cache directory.
var rowStore = &listing.Store[Row]{File: "speech_listings.json"}

// learnedRows persists per-model constraints learned from service refusals.
var learnedRows = listing.Learned[Row]{File: "speech_learned.json"}

// Rows returns the cached list if fresh, or fetches and caches a new list (falling back to stale cache on error).
// Set refresh to true to bypass cache freshness.
func (j *Job) Rows(ctx context.Context, l List, refresh bool) ([]Row, error) {
	return rowStore.Get(ctx, j.Config, l.key(), l.Fresh, refresh, l.Read)
}

// Taught updates the cached list with accepted values reported by a service refusal, preserving known metadata.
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

// Learned returns previously learned constraints for service and model on this profile.
func (j *Job) Learned(service, model string) Row {
	return learnedRows.Get(j.Config, service+"\x00"+model)
}

// Learn updates learned constraints for service and model.
func (j *Job) Learn(service, model string, change func(learned *Row)) {
	learnedRows.Update(j.Config, service+"\x00"+model, func(learned *Row) {
		learned.ID = model
		change(learned)
	})
}

// Facts merges learned constraints with listed metadata for model.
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

// Choose returns the configured setting value, or selects the first matching row from l.
// Returns a Misconfigured error naming setting if unset and no matching entry is available.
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
		return "", Misconfigured(fmt.Sprintf("No %s is set, and %s does not publish a list. Set %s.", what, l.Service, title))
	case err != nil:
		return "", Misconfigured(fmt.Sprintf("No %s is set, and the %s list could not be read: %v. Set %s.", what, l.Service, err, title))
	}
	return "", Misconfigured(fmt.Sprintf("No %s is set, and %s has no matching entries. Set %s.", what, l.Service, title))
}

// Refusal extracts structured refusal metadata from an *APIError or *StatusError.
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

// Context returns the request context for the job, or context.Background() if unset.
func (j *Job) Context() context.Context { return j.context() }
