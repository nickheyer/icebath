package app

import (
	"reflect"
	"strings"
	"testing"
	"unicode"

	"github.com/charmbracelet/x/ansi"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// TestDrawnRowsKnowTheirMargin verifies that every transcript row records how many cells it opens with that are margin, so a sweep
// can leave them: the quote bar of what the user said, the indent of a reply and the bar beside a tool's output hold no text, and
// the text follows right after.
func TestDrawnRowsKnowTheirMargin(t *testing.T) {
	c := &chat{kit: &tui.Kit{Env: &cards.Env{Theme: theme.Blackwall()}}, desk: &desk{}, markdown: render.NewMarkdown()}
	c.painted.owner, c.painted.opens = map[string]part{}, map[string]bool{}
	c.log.entries = []entry{
		{message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "asked something"}},
		{message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "replied here\n\n    kept := indented"}},
		{message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "result line"}},
	}
	for i, want := range []struct {
		site, word string
		lead       int
	}{
		{"what the user said", "asked", quoteLead},
		{"a reply", "replied", space.Lead},
		{"a tool's output", "result", space.Lead},
	} {
		rows := c.draw(part{kind: partEntry, index: i}, 120)
		found := false
		for _, r := range rows {
			plain := ansi.Strip(r.text)
			if strings.TrimSpace(plain) == "" || r.fold != "" {
				continue
			}
			if margin := ansi.Cut(plain, 0, r.lead); strings.ContainsFunc(margin, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
				t.Errorf("margin of a row of %s holds text: %q in %q", want.site, margin, plain)
			}
			if !strings.Contains(plain, want.word) {
				continue
			}
			found = true
			if r.lead != want.lead {
				t.Errorf("row of %s opens with %d cells of margin, want %d: %q", want.site, r.lead, want.lead, plain)
			}
			if text := ansi.Cut(plain, r.lead, ansi.StringWidth(plain)); !strings.HasPrefix(text, want.word) {
				t.Errorf("text of a row of %s = %q, want it to start with %q", want.site, text, want.word)
			}
		}
		if !found {
			t.Errorf("%s drew no row saying %q: %q", want.site, want.word, rowTexts(rows))
		}
	}
	// Indentation the reply wrote itself is text: only the layout's own indent is margin.
	for _, r := range c.draw(part{kind: partEntry, index: 1}, 120) {
		if plain := ansi.Strip(r.text); strings.Contains(plain, "kept := indented") && r.lead != space.Lead {
			t.Errorf("a row of code in a reply opens with %d cells of margin, want only the layout's %d: %q", r.lead, space.Lead, plain)
		}
	}
}

// TestAWindowTellsItsTextFromItsFurniture verifies the runs of text a session window reports for a sweep: a transcript row's text
// from past its margin to the scrollbar rail, none for a fold header, a picture or a row past the end, text across the window in
// the rows above and below the transcript, and none in the prompt. It also verifies the rows it hands a sweep that scrolled.
func TestAWindowTellsItsTextFromItsFurniture(t *testing.T) {
	c := &chat{desk: &desk{}}
	c.lines = []row{
		{text: "| asked something", lead: 2},
		{},
		{text: "> Reasoning", fold: "think"},
		{text: "  \x1b[1mreplied\x1b[m here", lead: 2},
		{text: "    nested", lead: 4},
		{text: "  [picture]", edge: true},
	}
	c.above, c.rows, c.shown, c.top = 1, 8, 8, 0
	c.cols, c.wide, c.barX = 40, 40, 38
	c.below = c.above + c.rows
	c.prompt = c.below + space.Gap
	for name, want := range map[int][]wm.Span{
		0:            {{From: 0, To: 40}},
		1:            {{From: 2, To: 38}},
		2:            {{From: 0, To: 38}},
		3:            nil,
		4:            {{From: 2, To: 38}},
		5:            {{From: 4, To: 38}},
		6:            nil,
		7:            nil,
		c.below:      nil,
		c.prompt:     nil,
		c.prompt + 3: nil,
		-1:           nil,
	} {
		if got := c.Sweeps(name, nil); len(got) != len(want) || len(got) > 0 && !reflect.DeepEqual(got, want) {
			t.Errorf("text in row %d = %v, want %v", name, got, want)
		}
	}
	// Without a rail the text runs to the edge of the transcript.
	c.barX = 0
	if got := c.Sweeps(1, nil); !reflect.DeepEqual(got, []wm.Span{{From: 2, To: 40}}) {
		t.Errorf("text in a row with no rail beside it = %v, want it to reach the edge", got)
	}
	c.barX = 38
	// Scrolled three lines down, the rows above the transcript's first row are the lines scrolled out of view.
	c.top = 3
	rows := c.SweepRows(c.above-3, c.above+1)
	want := []wm.Swept{
		{Text: "| asked something", Span: wm.Span{From: 2, To: 38}},
		{Text: "", Span: wm.Span{From: 0, To: 38}},
		{Text: "> Reasoning"},
		{Text: "  replied here", Span: wm.Span{From: 2, To: 38}},
		{Text: "    nested", Span: wm.Span{From: 4, To: 38}},
	}
	if !reflect.DeepEqual(rows, want) {
		t.Errorf("rows of a scrolled transcript = %+v, want %+v", rows, want)
	}
	if rows := c.SweepRows(c.above-5, c.above-4); len(rows) != 2 || rows[0] != (wm.Swept{}) || rows[1] != (wm.Swept{}) {
		t.Errorf("rows past the top of the transcript = %+v, want two empty rows", rows)
	}
	if top, bottom := c.SweepArea(); top != c.above || bottom != c.above+c.shown {
		t.Errorf("scrolling rows = [%d, %d), want the transcript's", top, bottom)
	}
}
