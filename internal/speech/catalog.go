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

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The catalog sizes: the voice limit for a catalog setting's list, the voice limit for one search page, and the page size find_voices uses
// when the model does not give a page size.
const (
	catalogList = 200
	catalogPage = 100
	catalogSize = 20
)

// voiceIDChars is the voice id length limit. describedChars is the context budget for one voice's description in a catalog for the model: a
// longer one is cut and ends with "...".
const (
	voiceIDChars   = 256
	describedChars = 240
)

// Catalog lists the voices for a speech service, and the host offers the catalog twice: as the voice list on the service page in Voice,
// where a user picks the voice that the setting stores, and to the model, which can pick a voice for each call with voice_id after
// searching with find_voices.
type Catalog struct {
	// Setting that keeps the voice a user picked
	Setting string
	// The model may pick a voice for each call
	Picks bool
	// What the voices are of, as the model is told it, such as Narrator of the extension acme
	Title string
	// One page of the voices a search finds
	Find func(ctx context.Context, job *Job, search Search) (Page, error)
}

// What a search of a catalog asks: words of a voice's name or description, a language, a gender, the cursor of the page asked for, empty
// for the first, and the most voices the page holds
type Search struct {
	Query, Language, Gender, Cursor string
	Size                            int
}

// One page of a catalog: its voices, the cursor of the next page, empty after the last, and how many voices the search finds in all, 0
// when not known
type Page struct {
	Voices []Persona
	Next   string
	Total  int
}

// One voice of a catalog: the id a call or the setting names it by, the name a user knows it by, the languages it speaks as BCP 47 codes,
// its gender, the styles it speaks in, the samples a second of its audio, what it is, and the address of a sample of it
type Persona struct {
	ID, Name  string
	Languages []string
	Gender    string
	Styles    []string
	Rate      int
	About     string
	Preview   string
}

// The voice as the host offers it: the voices of its catalog as the list of the catalog's setting and, where the model may pick, as
// voice_id and find_voices, unless the voice gives either of its own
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

// Voices of the catalog a user picks from, page after page until the list holds its most or the catalog has no more. What the pages
// before a failure gave, otherwise the failure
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

// What a picker says of a voice beside its name, as the pickers of the built in voices say it: its languages, gender, styles and rate, then
// what it is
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

// Picking a voice for each call from the catalog, of the service with the title
func (c *Catalog) picker(title string) *Picker {
	return &Picker{
		Sentence: "The provider is user-configured (" + title + "). Pick a voice per call with voice_id, found with find_voices.",
		About:    title + " voice for this audio (a voice_id from find_voices). Omit to use the user's configured voice.",
		Search:   searchSchema(),
		Valid:    validVoice,
		Find:     c.find,
	}
}

// Schema of the find_voices argument of a catalog
func searchSchema() map[string]any {
	text := func(about string) map[string]any { return map[string]any{"type": "string", "description": about} }
	return map[string]any{
		"type": "object",
		"description": "Search voices instead of speaking (text is then not needed). Returns a page of voices with voice_id, name, languages, " +
			"gender, styles and description. Pass next_page back as page. You can't hear voices: choose from what each says of itself.",
		"properties": map[string]any{
			"query":     text("Words from the voice's name or description, e.g. 'calm narrator'."),
			"language":  text("Language code, e.g. en or en-GB."),
			"gender":    text("e.g. female, male, neutral."),
			"page":      text("next_page from the previous result."),
			"page_size": map[string]any{"type": "integer", "description": fmt.Sprintf("1-%d, default %d.", catalogPage, catalogSize)},
		},
	}
}

// validVoice refuses a voice id that no catalog returns: an empty id, a too long id, or one with characters an id can't have.
func validVoice(id string) error {
	if id == "" || len(id) > voiceIDChars || strings.ContainsFunc(id, unicode.IsControl) {
		return fmt.Errorf("%q is not a voice id: use a voice_id that find_voices returned.", id)
	}
	return nil
}

// One page of the catalog for a find_voices argument, as the model reads it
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
