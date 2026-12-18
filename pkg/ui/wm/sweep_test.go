package wm

import (
	"reflect"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// furnished is a test card whose rows hold text beside furniture: a header row, a margin, a scrollbar and a second column of text.
type furnished struct {
	quoting
	// text holds the runs of text in each row of the view. A row it leaves out is all furniture.
	text map[int][]Span
	// top and bottom bound the rows that scroll, scrolled counts the rows scrolled so far, and all holds every scrolling row.
	top, bottom, scrolled int
	all                   []Swept
}

func (c *furnished) Update(tea.Msg) (Card, tea.Cmd) { return c, nil }

func (c *furnished) Selectable() bool { return true }

func (c *furnished) Sweeps(y int, spans []Span) []Span { return append(spans, c.text[y]...) }

// scrolling is a furnished card whose rows [top, bottom) scroll.
type scrolling struct{ furnished }

func (c *scrolling) Update(tea.Msg) (Card, tea.Cmd) { return c, nil }

func (c *scrolling) SweepArea() (top, bottom int) { return c.top, c.bottom }

func (c *scrolling) SweepScroll(rows int) int {
	c.scrolled += rows
	return rows
}

func (c *scrolling) SweepRows(from, to int) []Swept {
	var rows []Swept
	for y := from; y <= to; y++ {
		if i := c.scrolled + y - c.top; i >= 0 && i < len(c.all) {
			rows = append(rows, c.all[i])
		} else {
			rows = append(rows, Swept{})
		}
	}
	return rows
}

// furnishedLines is the view of a furnished card: a fold header, three rows of text behind margins of two and four cells, a
// scrollbar in column 19 and a side column of text from column 21.
var furnishedLines = []string{
	"> Header           |",
	"  alpha beta       | side one",
	"  gamma            | side two",
	"    delta          |",
}

func furnishedText() map[int][]Span {
	return map[int][]Span{1: {{2, 18}, {21, 30}}, 2: {{2, 18}, {21, 30}}, 3: {{4, 18}}}
}

// sweep opens card on a stage, sweeps it from one content cell to another and returns what the sweep copies and the cells it lit.
func sweep(t *testing.T, card Card, x0, y0, x1, y1 int) (string, func(x, y int) bool) {
	t.Helper()
	m := stage(t, 120, 40)
	m.Open(m.Active(), card)
	m.settleCounting(t)
	e := m.entryOf(card)
	if e == nil || e.raw.Buffer == nil {
		t.Fatal("card view was not rendered")
	}
	c := m.contentRect(e.frame())
	m.beginSelection(e, c.X+x0, c.Y+y0)
	if m.sel == nil {
		t.Fatal("no sweep began")
	}
	m.extendSelection(c.X+x1, c.Y+y1)
	text := m.sel.text()
	e.dirty, m.owed = true, true
	m.View()
	return text, func(x, y int) bool {
		cell := m.buf.CellAt(c.X+x, c.Y+y+barHeight)
		return cell != nil && cell.Style.Bg == m.theme.Ice
	}
}

// TestASweepTakesTextAndLeavesFurniture verifies that a sweep copies and lights only cells that hold text, keeps to the column of
// text it began in, and leaves out a row that is all furniture instead of copying a blank line for it.
func TestASweepTakesTextAndLeavesFurniture(t *testing.T) {
	card := func() *furnished {
		return &furnished{quoting: quoting{title: "furnished", lines: furnishedLines}, text: furnishedText()}
	}
	// From the margin of the first text row to past the end of the last: the anchor moves onto the text beside it.
	text, lit := sweep(t, card(), 0, 1, 40, 3)
	if want := "alpha beta\ngamma\ndelta"; text != want {
		t.Errorf("sweep from the margin copied %q, want %q", text, want)
	}
	for name, at := range map[string][2]int{"the margin": {0, 1}, "a deeper margin": {3, 3}, "the scrollbar": {19, 2},
		"the side column": {24, 2}, "the header": {2, 0}} {
		if lit(at[0], at[1]) {
			t.Errorf("sweep of the first column lit %s at %v", name, at)
		}
	}
	for name, at := range map[string][2]int{"the first text cell": {2, 1}, "text": {5, 2}, "blank text": {15, 2}, "indented text": {4, 3}} {
		if !lit(at[0], at[1]) {
			t.Errorf("sweep of the first column did not light %s at %v", name, at)
		}
	}
	// From a row that is all furniture the sweep keeps to the nearest column of text, and that row adds no line.
	if text, _ := sweep(t, card(), 5, 0, 8, 2); text != "alpha beta\ngamma" {
		t.Errorf("sweep from the header copied %q, want the two rows of text below it", text)
	}
	// The side column is text of its own: a sweep begun in it takes none of the column beside it.
	text, lit = sweep(t, card(), 23, 1, 29, 2)
	if want := "de one\nside two"; text != want {
		t.Errorf("sweep of the side column copied %q, want %q", text, want)
	}
	if lit(5, 2) || lit(19, 2) || !lit(25, 2) {
		t.Error("sweep of the side column lit cells outside it or left its own text unlit")
	}
	// A sweep that ends in a margin takes nothing of that last row.
	if text, _ := sweep(t, card(), 2, 1, 1, 3); text != "alpha beta\ngamma" {
		t.Errorf("sweep ending in a margin copied %q, want the rows above it", text)
	}
	// A card that tells no furniture apart is all text, as before.
	plain := &selectable{quoting{title: "plain", lines: furnishedLines}}
	if text, lit := sweep(t, plain, 0, 0, 40, 1); text != "> Header           |\n  alpha beta       | side one" || !lit(0, 0) || !lit(19, 1) {
		t.Errorf("sweep of a card that is all text copied %q", text)
	}
}

// selectable makes a test card sweepable by the mouse without telling text from furniture.
type selectable struct{ quoting }

func (c *selectable) Update(tea.Msg) (Card, tea.Cmd) { return c, nil }

func (c *selectable) Selectable() bool { return true }

// TestASweepReadsRowsScrolledOutOfView verifies that a sweep whose anchor has scrolled out of the scrolling rows copies them from the
// card, keeping to each row's text and leaving out rows of furniture, and lights nothing above the scrolling rows.
func TestASweepReadsRowsScrolledOutOfView(t *testing.T) {
	card := &scrolling{furnished{quoting: quoting{title: "scrolling", lines: furnishedLines}, text: furnishedText(), top: 1, bottom: 4,
		all: []Swept{
			{Text: "  first line", Span: Span{2, 18}},
			{Text: "> Folded", Span: Span{}},
			{Text: "  alpha beta", Span: Span{2, 18}},
			{Text: "  gamma", Span: Span{2, 18}},
			{Text: "    delta", Span: Span{4, 18}},
		}, scrolled: 2}}
	m := stage(t, 120, 40)
	m.Open(m.Active(), card)
	m.settleCounting(t)
	e := m.entryOf(card)
	c := m.contentRect(e.frame())
	m.beginSelection(e, c.X+4, c.Y+1)
	if m.sel == nil || m.sel.scroller == nil {
		t.Fatal("sweep did not begin in the scrolling rows")
	}
	m.extendSelection(c.X+6, c.Y+2)
	// The text scrolled two rows under the sweep, which moves its anchor above the scrolling rows.
	m.sel.y0 -= 2
	if got, want := m.sel.text(), "rst line\nalpha beta\ngamma"; got != want {
		t.Errorf("sweep with its anchor scrolled out of view copied %q, want %q", got, want)
	}
	e.dirty, m.owed = true, true
	m.View()
	if cell := m.buf.CellAt(c.X+4, c.Y+0+barHeight); cell != nil && cell.Style.Bg == m.theme.Ice {
		t.Error("sweep lit the row above the scrolling rows")
	}
	if cell := m.buf.CellAt(c.X+4, c.Y+1+barHeight); cell == nil || cell.Style.Bg != m.theme.Ice {
		t.Error("sweep did not light the scrolling row under it")
	}
}

// TestTabsKeepTheirHeaderOutOfASweep verifies that tabs pass the text of the active tab down below their header, which is furniture,
// and that a tab telling no furniture apart is all text below it.
func TestTabsKeepTheirHeaderOutOfASweep(t *testing.T) {
	told := &furnished{quoting: quoting{title: "told", lines: furnishedLines}, text: furnishedText()}
	tabs := NewTabs(theme.Theme{}, "tabs", "", told)
	if got := tabs.Sweeps(0, nil); len(got) != 0 {
		t.Errorf("text in the tab header = %v, want none", got)
	}
	if got, want := tabs.Sweeps(tabHead+1, nil), furnishedText()[1]; !reflect.DeepEqual(got, want) {
		t.Errorf("text in the row below the header = %v, want %v", got, want)
	}
	plain := NewTabs(theme.Theme{}, "tabs", "", &quoting{title: "plain", lines: furnishedLines})
	if got := plain.Sweeps(tabHead, nil); len(got) != 1 || got[0].From != 0 || got[0].To < len(furnishedLines[0]) {
		t.Errorf("text below the header of a tab that is all text = %v, want one run across the row", got)
	}
}

func TestCutTakesCellsOutOfRuns(t *testing.T) {
	for name, c := range map[string]struct {
		spans    []Span
		from, to int
		want     []Span
	}{
		"nothing to cut":       {[]Span{{2, 8}}, 5, 5, []Span{{2, 8}}},
		"clear of the runs":    {[]Span{{2, 8}}, 8, 12, []Span{{2, 8}}},
		"the right end":        {[]Span{{2, 8}}, 6, 12, []Span{{2, 6}}},
		"the left end":         {[]Span{{2, 8}}, 0, 4, []Span{{4, 8}}},
		"inside one run":       {[]Span{{2, 8}, {10, 14}}, 4, 6, []Span{{2, 4}, {6, 8}, {10, 14}}},
		"a whole run":          {[]Span{{2, 8}, {10, 14}}, 2, 8, []Span{{10, 14}}},
		"across two runs":      {[]Span{{2, 8}, {10, 14}}, 6, 12, []Span{{2, 6}, {12, 14}}},
		"every run":            {[]Span{{2, 8}, {10, 14}}, 0, 20, []Span{}},
		"no runs to cut from":  {nil, 0, 4, []Span{}},
		"the middle of a lone": {[]Span{{0, 3}}, 1, 2, []Span{{0, 1}, {2, 3}}},
	} {
		got := Cut(append([]Span{}, c.spans...), c.from, c.to)
		if len(got) != len(c.want) || len(got) > 0 && !reflect.DeepEqual(got, c.want) {
			t.Errorf("Cut of %s = %v, want %v", name, got, c.want)
		}
	}
}
