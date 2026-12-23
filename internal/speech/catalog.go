package speech

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Catalog paging and size limits for settings lists and model find_voices searches.
const (
	catalogList = 200
	catalogPage = 100
	catalogSize = 20
)

// Voice ID and catalog description length limits.
const (
	voiceIDChars   = 256
	describedChars = 240
)

// Catalog lists voices for a speech service, populating both the settings picker and the model's find_voices tool.
type Catalog struct {
	// Setting stores the selected voice ID.
	Setting string
	// Picks enables per-call voice selection by the model.
	Picks bool
	// Title describes the voice group in tool prompts (for example, "Narrator from extension acme").
	Title string
	// Find returns a page of voices matching Search.
	Find func(ctx context.Context, job *Job, search Search) (Page, error)
}

// Search defines filter and pagination parameters for a catalog query.
type Search struct {
	Query, Language, Gender, Cursor string
	Size                            int
}

// Page stores a single page of catalog results and an optional next-page cursor.
type Page struct {
	Voices []Persona
	Next   string
	Total  int
}

// Persona describes a catalog voice entry.
type Persona struct {
	ID, Name  string
	Languages []string
	Gender    string
	Styles    []string
	Rate      int
	About     string
	Preview   string
}

// cataloged attaches Choices and Picker entries derived from Catalog when not explicitly provided.
func (v Voice) cataloged() Voice {
	c := v.Catalog
	if c == nil || c.Find == nil {
		return v
	}
	if c.Setting != "" && !slices.ContainsFunc(v.Choices, func(choice Choices) bool { return choice.Setting == c.Setting }) {
		v.Choices = append(slices.Clone(v.Choices), Choices{Setting: c.Setting, List: c.list})
	}
	if c.Picks && v.Picker == nil {
		v.Picker = c.picker(cmp.Or(c.Title, v.Title, v.Name))
	}
	return v
}

// list fetches catalog pages up to catalogList entries for the settings UI picker.
func (c *Catalog) list(ctx context.Context, job *Job) ([]Pick, error) {
	var picks []Pick
	seen := map[string]bool{}
	search := Search{Size: catalogPage}
	for len(picks) < catalogList {
		page, err := c.Find(ctx, job, search)
		if err != nil {
			if len(picks) > 0 {
				return picks, nil
			}
			return nil, err
		}
		for _, voice := range page.Voices {
			id := strings.TrimSpace(voice.ID)
			if id == "" || seen[id] || len(picks) == catalogList {
				continue
			}
			seen[id] = true
			picks = append(picks, Pick{Value: id, Title: cmp.Or(strings.TrimSpace(voice.Name), id), About: voice.about()})
		}
		if page.Next == "" || page.Next == search.Cursor || len(page.Voices) == 0 {
			break
		}
		search.Cursor = page.Next
	}
	return picks, nil
}

// about formats language, gender, style, sample rate, and description into a picker summary string.
func (p Persona) about() string {
	var parts []string
	if len(p.Languages) > 0 {
		parts = append(parts, strings.Join(p.Languages, ", "))
	}
	if gender := strings.TrimSpace(p.Gender); gender != "" {
		parts = append(parts, strings.ToLower(gender))
	}
	if len(p.Styles) > 0 {
		parts = append(parts, strings.Join(p.Styles, ", "))
	}
	if p.Rate > 0 {
		parts = append(parts, strconv.FormatFloat(float64(p.Rate)/1000, 'f', -1, 64)+" kHz")
	}
	if about := strs.Line(p.About); about != "" {
		parts = append(parts, about)
	}
	return strings.Join(parts, " · ")
}

// picker builds a Picker configuration for per-call model selection.
func (c *Catalog) picker(title string) *Picker {
	return &Picker{
		Sentence: "The provider is user-configured (" + title + "). Pick a voice per call with voice_id, found with find_voices.",
		About:    title + " voice for this audio (a voice_id from find_voices). Omit to use the user's configured voice.",
		Search:   searchSchema(),
		Valid:    validVoice,
		Find:     c.find,
	}
}

// searchSchema returns the JSON Schema for the find_voices parameter.
func searchSchema() map[string]any {
	text := func(about string) map[string]any { return map[string]any{"type": "string", "description": about} }
	return map[string]any{
		"type": "object",
		"description": "Search voices instead of speaking (text is then not needed). Returns a page of voices with voice_id, name, languages, " +
			"gender, styles, and description. Pass next_page back as page. Choose based on the voice metadata descriptions.",
		"properties": map[string]any{
			"query":     text("Words from the voice's name or description, e.g. 'calm narrator'."),
			"language":  text("Language code, e.g. en or en-GB."),
			"gender":    text("e.g. female, male, neutral."),
			"page":      text("next_page from the previous result."),
			"page_size": map[string]any{"type": "integer", "description": fmt.Sprintf("1-%d, default %d.", catalogPage, catalogSize)},
		},
	}
}

// validVoice rejects empty, oversized, or control-character voice IDs.
func validVoice(id string) error {
	if id == "" || len(id) > voiceIDChars || strings.ContainsFunc(id, unicode.IsControl) {
		return fmt.Errorf("%q is not a valid voice_id: use a voice_id returned by find_voices.", id)
	}
	return nil
}

// find executes a find_voices query and formats the response payload for the model.
func (c *Catalog) find(ctx context.Context, job *Job, query map[string]any) (map[string]any, error) {
	asked := func(name string) string {
		if !Held(query[name]) {
			return ""
		}
		return strings.TrimSpace(Text(query[name]))
	}
	search := Search{Query: asked("query"), Language: asked("language"), Gender: asked("gender"), Cursor: asked("page"), Size: catalogSize}
	if size, err := cast.ToIntE(query["page_size"]); err == nil && query["page_size"] != nil {
		search.Size = max(1, min(catalogPage, size))
	}
	page, err := c.Find(ctx, job, search)
	if err != nil {
		return nil, err
	}
	voices := []any{}
	for _, voice := range page.Voices {
		if strings.TrimSpace(voice.ID) == "" {
			continue
		}
		row := map[string]any{"voice_id": voice.ID, "name": cmp.Or(voice.Name, voice.ID)}
		if len(voice.Languages) > 0 {
			row["languages"] = voice.Languages
		}
		if voice.Gender != "" {
			row["gender"] = voice.Gender
		}
		if len(voice.Styles) > 0 {
			row["styles"] = voice.Styles
		}
		if voice.Rate > 0 {
			row["sample_rate"] = voice.Rate
		}
		if about := strs.Line(voice.About); about != "" {
			row["description"] = strs.Fit(about, describedChars, "...")
		}
		if voice.Preview != "" {
			row["preview_url"] = voice.Preview
		}
		voices = append(voices, row)
	}
	var next, configured any
	if page.Next != "" && page.Next != search.Cursor {
		next = page.Next
	}
	if c.Setting != "" {
		if id := job.Text(c.Setting, ""); id != "" {
			configured = id
		}
	}
	result := map[string]any{"success": true, "count": len(voices), "voices": voices, "next_page": next, "configured_voice_id": configured}
	if page.Total > 0 {
		result["total"] = page.Total
	}
	return result, nil
}
