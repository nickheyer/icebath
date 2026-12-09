package cards

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// formHostile is text a store or a service could hand a form: a color and a window title escape sequence, a carriage return, a
// bidirectional override and a hidden Unicode TAG character. formCalm is the same words with the line break the carriage return makes,
// which is what a form shows in its place
const (
	formHostile = "Plan\x1b[31m\x1b]0;x\x07 the\rrelease\u202e\U000E0041"
	formCalm    = "Plan the\nrelease"
)

// formColors matches the color and text style sequences a form draws with, which are no part of its words
var formColors = regexp.MustCompile(`\x1b\[[0-9;:]*m`)

// formOf returns a form that shows text at every kind of site a screen fills: the title, the send button, an intro line, a note, a
// button, and a typed field, a number with a unit, a choice and a list, each with a label and help. The choices show the text as a
// label with a meaning, as what Says returns for a value outside the choices, and as a value that nothing words. The list shows it as
// the label of a known item and as a typed item
func formOf(t *testing.T, text string) *Form {
	t.Helper()
	km := keys.Default()
	RegisterHubKeys(km)
	return NewForm(&Env{Theme: theme.Plain(), Keys: km, Ctx: t.Context()}, FormSpec{
		Title:  "Edit " + text,
		Intro:  []string{"About " + text, text},
		Submit: "Save " + text,
		Fields: []Field{
			{ID: "note", Kind: FieldNote, Label: "Note " + text},
			{ID: "typed", Label: "Typed " + text, Help: "Typed help " + text, Value: text},
			{ID: "count", Label: "Count " + text, Help: "Count help " + text, Kind: FieldNumber, Value: "3", Unit: "per " + text},
			{ID: "known", Label: "Known " + text, Help: "Known help " + text, Kind: FieldChoice, Value: "a",
				Choices: []Choice{{Value: "a", Label: "A " + text, Meaning: "A means " + text}, {Value: "b", Label: "B"}}},
			{ID: "said", Label: "Said", Kind: FieldChoice, Value: "outside", Says: func(string) string { return "Said " + text }},
			{ID: "raw", Label: "Raw", Kind: FieldChoice, Value: text},
			{ID: "list", Label: "List " + text, Help: "List help " + text, Kind: FieldList, Adding: "Add " + text,
				Value: ItemsValue([]string{"k", text}), Choices: []Choice{{Value: "k", Label: "K " + text}}},
			{ID: "press", Kind: FieldButton, Label: "Press " + text},
		},
	})
}

// formShown returns everything the form shows: its title, and its drawing with its buttons' words while the cursor is on each row in
// turn, from the first row down, so the help pane shows the help of every field and the meaning of each choice. The cursor moves by
// the form's own actions, as a key moves it
func formShown(f *Form) string {
	shown := []string{f.Title()}
	for range f.rows() {
		f.Update(wm.ActionMsg{ID: "form.prev"})
	}
	for range f.rows() {
		shown = append(shown, f.View(120, 80))
		for _, hint := range f.Hints() {
			shown = append(shown, hint.Label)
		}
		f.Update(wm.ActionMsg{ID: "form.next"})
	}
	return strings.Join(shown, "\n")
}

// formSafe checks that what a form shows holds no escape sequence but its colors, no carriage return, no bell, no bidirectional control
// and no TAG character, and returns it without its colors
func formSafe(t *testing.T, what, shown string) string {
	t.Helper()
	bare := formColors.ReplaceAllString(shown, "")
	if strings.ContainsFunc(bare, func(r rune) bool {
		return r == 0x1b || r == '\r' || r == 0x07 || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 || r >= 0xe0000 && r <= 0xe007f
	}) {
		t.Errorf("%s shows %q", what, bare)
	}
	return bare
}

// A form shows stored text as plain words at every site: the hostile text shows exactly as the calm text does, with every word kept,
// also in a refusal a screen or a check gives
func TestFormShowsStoredTextAsPlainWords(t *testing.T) {
	hostile, calm := formOf(t, formHostile), formOf(t, formCalm)
	got, want := formSafe(t, "the form", formShown(hostile)), formSafe(t, "the calm form", formShown(calm))
	if got != want {
		t.Errorf("the form shows the stored text as\n%s\nwant\n%s", got, want)
	}
	// A site with one row shows the text on one line, and an intro line, a note, a help, a meaning and a choice's words keep the break
	for _, site := range []string{"Edit Plan the release", "About Plan the", "Save Plan the release", "Note Plan the", "Typed Plan the release",
		"Typed help Plan the", "Count Plan the release", "Count help Plan the", "per Plan the release", "Known Plan the release",
		"Known help Plan the", "A Plan the release", "A means Plan the", "Said Plan the", "List Plan the release", "List help Plan the",
		"K Plan the release, Plan the release", "Press Plan the release"} {
		if !strings.Contains(got, site) {
			t.Errorf("the form lost the words %q", site)
		}
	}
	for _, f := range []*Form{hostile, calm} {
		f.SetError("typed", "Refused "+formHostile)
		f.SetError("count", "Refused "+formHostile)
	}
	got, want = formSafe(t, "the refused form", formShown(hostile)), formSafe(t, "the refused calm form", formShown(calm))
	if got != want || !strings.Contains(got, "Refused Plan the release") {
		t.Errorf("the form shows a refusal as\n%s\nwant\n%s", got, want)
	}
}

// A check's refusal shows as plain words too, and what a form sends is what it was given: the value of a choice and the items of a list
// stay as they are, and the screen's own choices are not changed
func TestFormKeepsTheValuesItSends(t *testing.T) {
	km := keys.Default()
	RegisterHubKeys(km)
	choices := []Choice{{Value: formHostile, Label: "Label " + formHostile, Meaning: "Meaning " + formHostile}}
	items := ItemsValue([]string{formHostile, "second"})
	f := NewForm(&Env{Theme: theme.Plain(), Keys: km, Ctx: t.Context()}, FormSpec{Fields: []Field{
		{ID: "pick", Label: "Pick", Kind: FieldChoice, Value: formHostile, Choices: choices},
		{ID: "list", Label: "List", Kind: FieldList, Value: items},
		{ID: "checked", Label: "Checked", Kind: FieldChoice, Value: "x", Check: func(string) string { return "Never " + formHostile }},
	}})
	if got := f.Values(); got["pick"] != formHostile || got["list"] != items {
		t.Errorf("the form sends %q and %q, want the values it was given", got["pick"], got["list"])
	}
	if !slices.Equal(ItemsOf(f.Value("list")), []string{formHostile, "second"}) {
		t.Errorf("the list holds %q", ItemsOf(f.Value("list")))
	}
	if choices[0].Label != "Label "+formHostile || choices[0].Meaning != "Meaning "+formHostile {
		t.Errorf("the form changed the screen's own choices to %+v", choices[0])
	}
	f.submit()
	shown := formSafe(t, "the form a check refused", formShown(f))
	if !strings.Contains(shown, "Never Plan the release") || !strings.Contains(shown, "Label Plan the release") ||
		!strings.Contains(shown, "Meaning Plan the") {
		t.Errorf("the form a check refused shows\n%s", shown)
	}
}

// An intro line keeps the colors and text styles its screen painted and loses everything else that is not a word
func TestIntroLineKeepsItsColors(t *testing.T) {
	for line, want := range map[string]string{
		"plain words": "plain words",
		"\x1b[1;38;5;9mbold\x1b[0m and dim\x1b[m":                                  "\x1b[1;38;5;9mbold\x1b[0m and dim\x1b[m",
		"\x1b[31mred\x1b[0m\x1b]0;title\x07 \x1b[2Kline\rnext\u202e\U000E0041\x07": "\x1b[31mred\x1b[0m line\nnext",
		"a\x1b]8;;https://example.test\x1b\\link\x1b]8;;\x1b\\":                    "alink",
	} {
		if got := painted(line); got != want {
			t.Errorf("painted(%q) = %q, want %q", line, got, want)
		}
	}
}
