package wm

import (
	"encoding/json"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// tabHead is the number of rows above the active card: the strip and the blank row that sets it apart.
const tabHead = 1 + space.Gap

// Several cards sharing one frame behind a tab strip, the active one receiving input and filling the rest
type Tabs struct {
	title  string
	glyph  string
	cards  []Card
	active int
	theme  theme.Theme
	spans  []int
	first  int
	// ahead is the forward marker's column after the last visible tab, marking the hidden tabs after it. It is -1 when every later tab is
	// visible
	ahead int
	// Count of the themes put on, and the strip as last drawn with what it was drawn from, so a frame the active card changes in does not
	// style the strip again
	look  uint64
	drawn struct {
		ok           bool
		look         uint64
		w, active    int
		titles       []string
		text         string
		spans        []int
		first, ahead int
	}
}

// Builds a tab group under a title and glyph holding the cards in order
func NewTabs(t theme.Theme, title, glyph string, cards ...Card) *Tabs {
	return &Tabs{title: title, glyph: glyph, cards: cards, theme: t, ahead: -1}
}

// Replaces the palette the strip paints with
func (g *Tabs) SetTheme(t theme.Theme) {
	g.theme = t
	g.look++
}

func (g *Tabs) Title() string { return g.title }
func (g *Tabs) Glyph() string { return g.glyph }
func (g *Tabs) Key() string   { return g.title }

func (g *Tabs) Init() tea.Cmd {
	cmds := make([]tea.Cmd, 0, len(g.cards))
	for _, c := range g.cards {
		cmds = append(cmds, c.Init())
	}
	return tea.Batch(cmds...)
}

// Cards held, in tab order
func (g *Tabs) Cards() []Card { return append([]Card(nil), g.cards...) }

// Tab shown, kept between runs by the key of its card
type tabsState struct {
	Tab string `json:"tab,omitempty"`
}

// Key of the active tab for the next run
func (g *Tabs) State() any {
	c, _ := g.Active()
	if c == nil {
		return tabsState{}
	}
	return tabsState{Tab: keyOf(c)}
}

// Shows the tab a saved state names, keeping the current one when no card has its key
func (g *Tabs) SetState(raw json.RawMessage) error {
	var st tabsState
	if err := json.Unmarshal(raw, &st); err != nil {
		return err
	}
	for i, c := range g.cards {
		if keyOf(c) == st.Tab {
			g.active = i
			return nil
		}
	}
	return nil
}

// Card under the active tab and its index
func (g *Tabs) Active() (Card, int) {
	if len(g.cards) == 0 {
		return nil, -1
	}
	return g.cards[g.active], g.active
}

func (g *Tabs) Len() int { return len(g.cards) }

// Reports whether the card is one of the tabs
func (g *Tabs) Holds(c Card) bool {
	for _, held := range g.cards {
		if held == c {
			return true
		}
	}
	return false
}

// Switches the active tab, telling the old and new cards about focus
func (g *Tabs) Select(i int) tea.Cmd {
	if i < 0 || i >= len(g.cards) || i == g.active {
		return nil
	}
	var cmds []tea.Cmd
	_, cmd := g.cards[g.active].Update(FocusMsg{})
	cmds = append(cmds, cmd)
	g.active = i
	_, cmd = g.cards[i].Update(FocusMsg{Focused: true})
	cmds = append(cmds, cmd)
	return tea.Batch(cmds...)
}

func (g *Tabs) cycle(d int) tea.Cmd {
	n := len(g.cards)
	if n < 2 {
		return nil
	}
	return g.Select(((g.active+d)%n + n) % n)
}

func (g *Tabs) MinSize() (int, int) {
	w, h := 0, 0
	for _, c := range g.cards {
		cw, ch := minSize(c)
		w, h = max(w, cw), max(h, ch)
	}
	return w, h + tabHead
}

func (g *Tabs) Selectable() bool {
	s, ok := g.current().(Selectable)
	return ok && s.Selectable()
}

// Takes every key as typed while the active tab does
func (g *Tabs) Raw() bool { return raw(g.current()) }

// Whether the shown tab has a use for the action
func (g *Tabs) Answers(action string) bool {
	if shown := g.current(); shown != nil {
		return answers(shown, action)
	}
	return true
}

// Keeps the frame clock running while the tab in front needs it, the tabs behind it showing nothing and moving on whenever the clock runs
func (g *Tabs) Awake() bool { return wakes(g.current()) }

// Lets the keys the active tab passes reach the manager while it takes keys raw
func (g *Tabs) Passes(k tea.KeyPressMsg) bool { return passes(g.current(), k) }

// Tracks the pointer while the active tab does
func (g *Tabs) Tracks() bool { return tracks(g.current()) }

func (g *Tabs) Status() string {
	if s, ok := g.current().(Statuser); ok {
		return s.Status()
	}
	return ""
}

// Cursor of the active card moved down past the strip and its padding
func (g *Tabs) Cursor() *tea.Cursor {
	c, ok := g.current().(Cursorer)
	if !ok {
		return nil
	}
	cur := c.Cursor()
	if cur == nil {
		return nil
	}
	out := *cur
	out.Y += tabHead
	return &out
}

func (g *Tabs) current() Card {
	if len(g.cards) == 0 {
		return nil
	}
	return g.cards[g.active]
}

// Contexts of the active tab, then the tab strip's own unless the tab takes every key raw
func (g *Tabs) Contexts() []string {
	out := append([]string(nil), contextsOf(g.current())...)
	if raw(g.current()) {
		return out
	}
	return append(out, keys.Tabs)
}

func (g *Tabs) Update(msg tea.Msg) (Card, tea.Cmd) {
	switch msg := msg.(type) {
	case ActionMsg:
		switch msg.ID {
		case "tabs.next":
			return g, g.cycle(1)
		case "tabs.prev":
			return g, g.cycle(-1)
		}
		return g, g.forward(msg)
	case tea.KeyPressMsg, tea.KeyReleaseMsg, tea.PasteMsg, tea.PasteStartMsg, tea.PasteEndMsg, tea.ClipboardMsg:
		return g, g.forward(msg)
	case Addressed:
		for i, c := range g.cards {
			if c == msg.Addressee() {
				next, cmd := c.Update(msg)
				if next != nil {
					g.cards[i] = next
				}
				return g, cmd
			}
		}
		return g, nil
	case tea.MouseClickMsg:
		if msg.Y == 0 {
			if i := g.tabAt(msg.X); i >= 0 && msg.Button == tea.MouseLeft {
				return g, g.Select(i)
			}
			return g, nil
		}
		if msg.Y < tabHead {
			return g, nil
		}
		return g, g.forward(shiftMouse(msg))
	case tea.MouseReleaseMsg, tea.MouseWheelMsg, tea.MouseMotionMsg:
		return g, g.forward(shiftMouse(msg.(tea.MouseMsg)))
	case TapMsg:
		if msg.Y < tabHead {
			return g, nil
		}
		msg.Y -= tabHead
		return g, g.forward(msg)
	case FocusMsg:
		return g, g.forward(msg)
	}
	cmds := make([]tea.Cmd, 0, len(g.cards))
	for i, c := range g.cards {
		next, cmd := c.Update(msg)
		if next != nil {
			g.cards[i] = next
		}
		cmds = append(cmds, cmd)
	}
	return g, tea.Batch(cmds...)
}

func (g *Tabs) forward(msg tea.Msg) tea.Cmd {
	if len(g.cards) == 0 {
		return nil
	}
	next, cmd := g.cards[g.active].Update(msg)
	if next != nil {
		g.cards[g.active] = next
	}
	return cmd
}

// Mouse event moved up past the strip and its padding so the active card sees content coordinates
func shiftMouse(msg tea.MouseMsg) tea.Msg {
	mo := msg.Mouse()
	mo.Y -= tabHead
	return relocate(msg, mo)
}

// Hands a press below the strip to the card shown, which may take hold of the pointer
func (g *Tabs) Grabs(x, y int) bool {
	return y >= tabHead && grabs(g.current(), x, y-tabHead)
}

// tabAt returns the index of the tab under column x on the strip, or -1. A marker for tabs out of view stands for the tab next to it.
func (g *Tabs) tabAt(x int) int {
	if len(g.spans) == 0 {
		return -1
	}
	if g.first > 0 && x >= 0 && x < g.spans[0] {
		return g.first - 1
	}
	for i := 0; i+1 < len(g.spans); i++ {
		if x >= g.spans[i] && x < g.spans[i+1] {
			return g.first + i
		}
	}
	if g.ahead >= 0 && x >= g.ahead && x < g.ahead+ansi.StringWidth(g.theme.Glyphs.Forward) {
		return g.first + len(g.spans) - 1
	}
	return -1
}

// tabW returns the columns tab i takes on the strip: the mark column, a blank, its title and a blank.
func (g *Tabs) tabW(i int) int {
	return ansi.StringWidth(g.theme.Glyphs.Notch) + 1 + ansi.StringWidth(g.cards[i].Title()) + 1
}

// backW returns the columns the marker for the tabs before the first one shown takes, with the blank after it.
func (g *Tabs) backW() int { return ansi.StringWidth(g.theme.Glyphs.Back) + 1 }

// scrollFor returns the index of the first tab to show. Tabs before the active tab are dropped from the start until the active tab fits
// within w columns, next to the markers for hidden tabs and the blank before the rule.
func (g *Tabs) scrollFor(w int) int {
	after := 1
	if g.active+1 < len(g.cards) {
		after += ansi.StringWidth(g.theme.Glyphs.Forward)
	}
	fits := func(from int) bool {
		x := after
		if from > 0 {
			x += g.backW()
		}
		for i := from; i <= g.active; i++ {
			x += g.tabW(i)
		}
		return x <= w
	}
	first := 0
	for first < g.active && !fits(first) {
		first++
	}
	return first
}

func (g *Tabs) View(w, h int) string {
	row := g.head(w)
	if h <= tabHead || len(g.cards) == 0 {
		return row
	}
	return row + strings.Repeat("\n", tabHead) + g.cards[g.active].View(w, h-tabHead)
}

// Strip of the tabs at the width, drawn again only when the theme, the width, the tab in front or a title changed
func (g *Tabs) head(w int) string {
	d := &g.drawn
	same := d.ok && d.look == g.look && d.w == w && d.active == g.active && len(d.titles) == len(g.cards)
	for i := 0; same && i < len(g.cards); i++ {
		same = d.titles[i] == g.cards[i].Title()
	}
	if same {
		g.spans, g.first, g.ahead = append(g.spans[:0], d.spans...), d.first, d.ahead
		return d.text
	}
	text := g.draw(w)
	d.ok, d.look, d.w, d.active, d.text, d.first, d.ahead = true, g.look, w, g.active, text, g.first, g.ahead
	d.titles = d.titles[:0]
	for _, c := range g.cards {
		d.titles = append(d.titles, c.Title())
	}
	d.spans = append(d.spans[:0], g.spans...)
	return text
}

// draw draws the tab strip at width w and records each visible tab's start column, the first visible tab and the forward marker's column.
// Each tab has a mark column, with the notch on the active tab, and its title at the lead column, and the active tab is highlighted. The
// rule continues after the tabs, with one blank cell before it.
func (g *Tabs) draw(w int) string {
	t := g.theme
	g.spans, g.ahead = g.spans[:0], -1
	var sb strings.Builder
	x := 0
	if len(g.cards) > 0 {
		g.first = g.scrollFor(w)
	}
	dim := lipgloss.NewStyle().Foreground(t.TextDim)
	if g.first > 0 {
		sb.WriteString(dim.Render(t.Glyphs.Back + " "))
		x = g.backW()
	}
	forward := ansi.StringWidth(t.Glyphs.Forward)
	last := g.first
	for i := g.first; i < len(g.cards); i++ {
		after := 1
		if i+1 < len(g.cards) {
			after += forward
		}
		// scrollFor guarantees that the tabs up to the active tab fit. Later tabs show while they leave room for the forward marker
		if x+g.tabW(i)+after > w && (i > g.active || x+g.tabW(i)+1 > w) {
			break
		}
		mark := strings.Repeat(" ", ansi.StringWidth(t.Glyphs.Notch))
		seg := dim.Render(mark + " " + g.cards[i].Title() + " ")
		if i == g.active {
			tint := t.Steel
			if !t.Plain {
				tint = theme.Mix(t.Surface, t.Ice, 0.1)
			}
			base := lipgloss.NewStyle().Background(tint)
			seg = base.Foreground(t.Accent).Render(t.Glyphs.Notch) + base.Foreground(t.Text).Bold(true).Render(" "+g.cards[i].Title()+" ")
		}
		g.spans = append(g.spans, x)
		sb.WriteString(seg)
		x += g.tabW(i)
		last = i + 1
	}
	g.spans = append(g.spans, x)
	if last < len(g.cards) && x+forward <= w {
		g.ahead = x
		sb.WriteString(dim.Render(t.Glyphs.Forward))
		x += forward
	}
	if x < w {
		sb.WriteString(" " + lipgloss.NewStyle().Foreground(t.Steel).Render(strings.Repeat(t.Glyphs.Rule, w-x-1)))
	}
	return sb.String()
}

// Keeps every tab's own motion in step, reporting whether the shown one moved
func (g *Tabs) Animate(dt float64) bool {
	moved := false
	for i, c := range g.cards {
		a, ok := c.(Animator)
		if !ok {
			continue
		}
		if a.Animate(dt) && i == g.active {
			moved = true
		}
	}
	return moved
}

// Buttons of the active tab
func (g *Tabs) Hints() []Hint { return hintsOf(g.current()) }
