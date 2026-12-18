package wm

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

type linedCard struct {
	title string
	line  Line
}

func (c *linedCard) Title() string                  { return c.title }
func (c *linedCard) Init() tea.Cmd                  { return nil }
func (c *linedCard) Update(tea.Msg) (Card, tea.Cmd) { return c, nil }
func (c *linedCard) View(int, int) string           { return "" }
func (c *linedCard) Line() Line                     { return c.line }

func TestRestingSearchFieldHasExactColumnGap(t *testing.T) {
	m := stage(t, 120, 24)
	paletteKey := m.keys.Display("palette")
	if paletteKey == "" {
		t.Fatal("default keymap missing palette key")
	}

	want := 1 + ansi.StringWidth(m.theme.Glyphs.Search) + render.ColumnGap + ansi.StringWidth(paletteKey) + 1
	if got := m.restingWant(); got != want {
		t.Fatalf("restingWant() = %d, want %d", got, want)
	}
	if got := m.fieldWant(); got != want {
		t.Fatalf("fieldWant() without notice = %d, want %d", got, want)
	}

	m.rest(t)
	fx, fw := m.fieldBox()
	if fw != want {
		t.Fatalf("rendered field width = %d, want %d", fw, want)
	}
	var row strings.Builder
	for x := fx; x < fx+fw; x++ {
		if cell := m.buf.CellAt(x, 0); cell != nil {
			row.WriteString(cell.Content)
		}
	}
	expected := " " + m.theme.Glyphs.Search + strings.Repeat(" ", render.ColumnGap) + paletteKey + " "
	if row.String() != expected {
		t.Errorf("resting search field = %q, want %q", row.String(), expected)
	}
}

func TestBarTitleCapsLongSessionTitlesOnWholeWords(t *testing.T) {
	m := stage(t, 160, 24)
	long := "Hey can you review currently staged changes, feel free to spin up a subagent or two"
	got := m.barTitle(long)
	if ansi.StringWidth(got) > barTitleMax {
		t.Errorf("barTitle(%q) = %q (width %d), want <= %d", long, got, ansi.StringWidth(got), barTitleMax)
	}
	if !strings.HasSuffix(got, m.theme.Glyphs.Ellipsis) {
		t.Errorf("barTitle(%q) = %q, want ellipsis suffix", long, got)
	}
	if strings.Contains(got, "chang...") {
		t.Errorf("barTitle cut a word mid-word: %q", got)
	}
	short := "Short session title"
	if got := m.barTitle(short); got != short {
		t.Errorf("barTitle(%q) = %q, want unchanged", short, got)
	}
}

func TestFrontSessionTitleBlendsTowardTextForContrast(t *testing.T) {
	m := stage(t, 160, 24)
	m.SetTheme(theme.Blackwall())
	m.report = func() Status {
		return Status{
			Sessions: []Entry{{Key: "s1", Title: "Review staged changes", Signal: Idle, Front: true, Family: 0}},
		}
	}
	m.BarChanged()
	m.rest(t)
	if len(m.sessions) == 0 {
		t.Fatal("expected session spot on bar")
	}
	s := m.sessions[0]
	// Text starts after lead blank, mark, and space: s.x + 3
	cell := m.buf.CellAt(s.x+3, 0)
	if cell == nil || cell.Content != "R" {
		t.Fatalf("expected 'R' at col %d, got %+v", s.x+3, cell)
	}
	if theme.SameColor(cell.Style.Fg, m.theme.Accent) {
		t.Errorf("front session text uses raw Accent (%v) instead of contrast-blended foreground", cell.Style.Fg)
	}
	wantFg := theme.Mix(m.theme.Accent, m.theme.Text, 0.55)
	if !theme.SameColor(cell.Style.Fg, wantFg) {
		t.Errorf("front session text fg = %v, want %v", cell.Style.Fg, wantFg)
	}
}

func TestPaintLineBackfillsSurfaceBackground(t *testing.T) {
	m := stage(t, 100, 24)
	m.SetTheme(theme.Blackwall())
	card := &linedCard{
		title: "Session",
		line:  Line{Doing: render.Warm("subagents 2 of 3 at once", m.theme)},
	}
	m.Open(m.Active(), card)
	m.rest(t)
	e := m.entryOf(card)
	rowY := e.box.Y + barHeight
	found := false
	for x := 0; x < m.width; x++ {
		cell := m.buf.CellAt(x, rowY)
		if cell == nil || cell.Content != "s" {
			continue
		}
		// Check whether "subagents" starts here.
		var word strings.Builder
		for k := 0; k < 9 && x+k < m.width; k++ {
			if c := m.buf.CellAt(x+k, rowY); c != nil {
				word.WriteString(c.Content)
			}
		}
		if word.String() == "subagents" {
			found = true
			for k := 0; k < len("subagents 2 of 3 at once"); k++ {
				c := m.buf.CellAt(x+k, rowY)
				if c == nil || !theme.SameColor(c.Style.Bg, m.theme.Surface) {
					t.Errorf("cell %d (%q) on top edge line has bg=%v, want Surface (%v)", x+k, c.Content, c.Style.Bg, m.theme.Surface)
				}
			}
			break
		}
	}
	if !found {
		t.Fatalf("did not find Doing line on window top border row %d", rowY)
	}
}
