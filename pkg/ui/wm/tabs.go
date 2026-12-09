package wm

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// tabHead is the number of rows above the active card: the strip with its rule, which is a line, and the space.InsetY blank rows between
// that line and the card's text.
const tabHead = 1 + space.InsetY

// Tabs is several cards sharing one frame behind a tab strip. The active card receives input and fills the rest. A strip too narrow for
// every tab scrolls sideways: an arrow at each end with hidden tabs scrolls the strip a tab toward them when pressed, and so does the
// wheel over the strip, so the mouse reaches and presses every tab.
type Tabs struct {
	title  string
	glyph  string
	cards  []Card
	active int
	theme  theme.Theme
	spans  []int
	// first is the first tab on the strip as last drawn, start is the strip's scroll place, which the arrows and the wheel move, and
	// revealed is the tab that the strip last scrolled into view, so the strip scrolls to the active tab only once it changed
	first, start, revealed int
	// ahead is the forward arrow's column after the last visible tab, marking the hidden tabs after it. It is -1 when every later tab is
	// visible
	ahead int
	// hot is the arrow under the pointer, which lights: arrowBack or arrowAhead. It is zero while the pointer is on neither arrow.
	hot int
	// labels has each tab's title form on the strip as last drawn: the longest form that fits the strip whole beside both arrows
	labels []string
	// wheel debounces strip wheel turns so trackpad inertia does not fly through every tab at once.
	wheel struct {
		dir   int
		last  time.Time
		moved time.Time
	}
	// look counts the themes put on, and drawn has the strip as last drawn with its inputs, so a frame that only changes the active card
	// does not style the strip again
	look  uint64
	drawn struct {
		ok               bool
		look             uint64
		w, active, start int
		hot              int
		titles           []string
		text             string
		spans            []int
		first, ahead     int
	}
}

// The strip's arrows, which Tabs.hot names while the pointer is on one
const (
	arrowBack = iota + 1
	arrowAhead
)

// NewTabs builds a tab group under a title and glyph holding the cards in order.
func NewTabs(t theme.Theme, title, glyph string, cards ...Card) *Tabs {
	return &Tabs{title: title, glyph: glyph, cards: cards, theme: t, ahead: -1, revealed: -1}
}

// Replaces the palette the strip paints with
func (g *Tabs) SetTheme(t theme.Theme) {
	g.theme = t
	g.look++
}

func (g *Tabs) Title() string {
	if len(g.cards) > 0 && g.active >= 0 && g.active < len(g.cards) {
		if title := g.cards[g.active].Title(); title != "" {
			return title
		}
	}
	return g.title
}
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

// tabsState keeps the shown tab between runs, identified by its card key.
type tabsState struct {
	Tab string `json:"tab,omitempty"`
}

// State returns the active tab card key for the next run.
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

// Select switches the active tab, telling the old and new cards about focus. The old card puts out the light under the pointer, since it
// no longer shows.
func (g *Tabs) Select(i int) tea.Cmd {
	if i < 0 || i >= len(g.cards) || i == g.active {
		return nil
	}
	var cmds []tea.Cmd
	hover(g.cards[g.active], -1, -1)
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

// Awake keeps the frame clock running while the front tab needs it. The tabs behind it show nothing and advance whenever the clock runs.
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

// Cursor returns the active card cursor, moved down past the strip and its padding.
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

// Origin tells the shown card the screen cell where its content starts, under the strip and its padding, so a card in a tab learns its
// position the same way a card in its own frame does.
func (g *Tabs) Origin(x, y int) {
	if o, ok := g.current().(Positioned); ok {
		o.Origin(x, y+tabHead)
	}
}

// Contexts returns the active tab contexts, then the tab strip context unless the tab takes every key raw.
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
				g.keep(i, c, next)
				return g, cmd
			}
		}
		return g, nil
	case tea.MouseClickMsg:
		if msg.Y == 0 {
			if msg.Button != tea.MouseLeft {
				return g, nil
			}
			switch g.arrowAt(msg.X) {
			case arrowBack:
				g.start = g.first - 1
				return g, nil
			case arrowAhead:
				g.start = g.first + 1
				return g, nil
			}
			if i := g.tabAt(msg.X); i >= 0 {
				return g, g.Select(i)
			}
			return g, nil
		}
		if msg.Y < tabHead {
			return g, nil
		}
		return g, g.forward(shiftMouse(msg))
	case tea.MouseWheelMsg:
		// The wheel over a strip with tabs out of view scrolls the strip a tab, debounced against trackpad inertia, and anywhere else it
		// scrolls the shown card
		if msg.Y < tabHead && g.hidden() {
			dir := 0
			switch msg.Button {
			case tea.MouseWheelUp, tea.MouseWheelLeft:
				dir = -1
			case tea.MouseWheelDown, tea.MouseWheelRight:
				dir = 1
			default:
				return g, nil
			}
			now := time.Now()
			if dir != g.wheel.dir && now.Sub(g.wheel.last) > 40*time.Millisecond {
				g.wheel.moved = time.Time{}
			}
			g.wheel.dir, g.wheel.last = dir, now
			if !g.wheel.moved.IsZero() && now.Sub(g.wheel.moved) < 120*time.Millisecond {
				return g, nil
			}
			g.wheel.moved = now
			g.start = min(max(g.first+dir, 0), max(len(g.cards)-1, 0))
			return g, nil
		}
		mo := tea.Mouse(msg)
		mo.Y = max(mo.Y-tabHead, 0)
		return g, g.forward(tea.MouseWheelMsg(mo))
	case tea.MouseReleaseMsg, tea.MouseMotionMsg:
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
	for i, c := range slices.Clone(g.cards) {
		next, cmd := c.Update(msg)
		g.keep(i, c, next)
		cmds = append(cmds, cmd)
	}
	return g, tea.Batch(cmds...)
}

// keep stores the card that a tab's update returned in the tab's place. A tab that put another card in its place while it handled the
// message, like Replace does, stays replaced.
func (g *Tabs) keep(i int, was, next Card) {
	if next != nil && i < len(g.cards) && g.cards[i] == was {
		g.cards[i] = next
	}
}

func (g *Tabs) forward(msg tea.Msg) tea.Cmd {
	if len(g.cards) == 0 {
		return nil
	}
	shown, was := g.active, g.cards[g.active]
	next, cmd := was.Update(msg)
	g.keep(shown, was, next)
	return cmd
}

// SheetArea gives a sheet shown in the group's frame the part of the shown tab's content that tab gives its sheets, moved under the strip,
// or all of the tab's content under the strip when the tab has no sheet area, so a sheet never covers the strip.
func (g *Tabs) SheetArea(w, h int) Box {
	inner := Box{0, tabHead, w, max(h-tabHead, 0)}
	if s, ok := g.current().(SheetHolder); ok {
		a := s.SheetArea(inner.W, inner.H)
		a.Y += tabHead
		return a
	}
	return inner
}

// Mouse event moved up past the strip and its padding so the active card sees content coordinates
func shiftMouse(msg tea.MouseMsg) tea.Msg {
	mo := msg.Mouse()
	mo.Y -= tabHead
	return relocate(msg, mo)
}

// Grabs passes a press below the strip to the shown card, which may grab a control there.
func (g *Tabs) Grabs(x, y int) bool {
	return y >= tabHead && grabs(g.current(), x, y-tabHead)
}

// Hover lights the strip's arrow under the pointer and passes the pointer below the strip to the shown card. While the pointer is on the
// strip, the card hears that the pointer left it. It reports whether the strip's look or the card's look changed.
func (g *Tabs) Hover(x, y int) bool {
	hot := 0
	if y == 0 {
		hot = g.arrowAt(x)
	}
	changed := hot != g.hot
	g.hot = hot
	if y >= tabHead {
		return hover(g.current(), x, y-tabHead) || changed
	}
	return hover(g.current(), -1, -1) || changed
}

// Wheels reports whether a wheel turn at the cell scrolls the strip, which it does while it hides tabs, or one of the shown card's panes.
func (g *Tabs) Wheels(x, y int) bool {
	if y < tabHead {
		return g.hidden()
	}
	return wheels(g.current(), x, y-tabHead)
}

// hidden reports whether the strip as last drawn left tabs out of view at either end.
func (g *Tabs) hidden() bool {
	if len(g.spans) == 0 {
		return false
	}
	return g.first > 0 || g.first+len(g.spans)-1 < len(g.cards)
}

// arrowAt returns the arrow under column x on the strip as last drawn, or zero.
func (g *Tabs) arrowAt(x int) int {
	switch {
	case g.first > 0 && x >= 0 && len(g.spans) > 0 && x < g.spans[0]:
		return arrowBack
	case g.ahead >= 0 && x >= g.ahead && x < g.ahead+ansi.StringWidth(g.theme.Glyphs.Forward):
		return arrowAhead
	}
	return 0
}

// tabAt returns the index of the tab under column x on the strip, or -1.
func (g *Tabs) tabAt(x int) int {
	for i := 0; i+1 < len(g.spans); i++ {
		if x >= g.spans[i] && x < g.spans[i+1] {
			return g.first + i
		}
	}
	return -1
}

// tabW returns the columns tab i takes on the strip: the mark column, a blank, its title form and a blank.
func (g *Tabs) tabW(i int) int {
	return ansi.StringWidth(g.theme.Glyphs.Notch) + 1 + ansi.StringWidth(g.label(i)) + 1
}

// label returns tab i's title form on the strip as last drawn, and its full title before the strip was drawn.
func (g *Tabs) label(i int) string {
	if i < len(g.labels) {
		return g.labels[i]
	}
	return g.cards[i].Title()
}

// fitLabels takes each tab's longest title form that fits a strip w columns wide whole beside both markers, so a tab shows its title whole
// or its shorter form, and a tab without a form that fits is left off the strip.
func (g *Tabs) fitLabels(w int) {
	t := g.theme
	room := w - g.backW() - ansi.StringWidth(t.Glyphs.Forward) - 1 - ansi.StringWidth(t.Glyphs.Notch) - 2
	g.labels = g.labels[:0]
	for _, c := range g.cards {
		forms := titleForms(c)
		label := ""
		if len(forms) > 0 {
			label = forms[len(forms)-1]
		}
		for _, form := range forms {
			if ansi.StringWidth(form) <= room {
				label = form
				break
			}
		}
		g.labels = append(g.labels, label)
	}
}

// backW returns the columns the marker for the tabs before the first one shown takes, with the blank after it.
func (g *Tabs) backW() int { return ansi.StringWidth(g.theme.Glyphs.Back) + 1 }

// fitsThrough reports whether the tabs from tab from through tab to fit a strip w columns wide, beside the arrows for the tabs out of view
// at either end and the blank before the rule.
func (g *Tabs) fitsThrough(from, to, w int) bool {
	x := 1
	if from > 0 {
		x += g.backW()
	}
	if to+1 < len(g.cards) {
		x += ansi.StringWidth(g.theme.Glyphs.Forward)
	}
	for i := from; i <= to; i++ {
		x += g.tabW(i)
	}
	return x <= w
}

// scrollFor returns the index of the first tab to show on a strip w columns wide: the strip's scroll place, moved just enough to show the
// active tab whole once the active tab changed since the strip last showed it, and never past the place that shows the last tab, so the
// arrows and the wheel scroll the strip without leaving room at its end.
func (g *Tabs) scrollFor(w int) int {
	n := len(g.cards)
	first := min(max(g.start, 0), n-1)
	if g.revealed != g.active {
		first = min(first, g.active)
		for first < g.active && !g.fitsThrough(first, g.active, w) {
			first++
		}
		g.revealed = g.active
	}
	for first > 0 && g.fitsThrough(first-1, n-1, w) {
		first--
	}
	g.start = first
	return first
}

func (g *Tabs) View(w, h int) string {
	row := g.head(w)
	if h <= tabHead || len(g.cards) == 0 {
		return row
	}
	return row + strings.Repeat("\n", tabHead) + g.cards[g.active].View(w, h-tabHead)
}

// head returns the tab strip at the width, drawn again only when the theme, the width, the active tab, the strip's scroll place, the arrow
// under the pointer or a title changed.
func (g *Tabs) head(w int) string {
	d := &g.drawn
	same := d.ok && d.look == g.look && d.w == w && d.active == g.active && d.start == g.start && d.hot == g.hot &&
		g.revealed == g.active && len(d.titles) == len(g.cards)
	for i := 0; same && i < len(g.cards); i++ {
		same = d.titles[i] == g.cards[i].Title()
	}
	if same {
		g.spans, g.first, g.ahead = append(g.spans[:0], d.spans...), d.first, d.ahead
		return d.text
	}
	text := g.draw(w)
	d.ok, d.look, d.w, d.active, d.start, d.hot, d.text, d.first, d.ahead = true, g.look, w, g.active, g.start, g.hot, text, g.first, g.ahead
	d.titles = d.titles[:0]
	for _, c := range g.cards {
		d.titles = append(d.titles, c.Title())
	}
	d.spans = append(d.spans[:0], g.spans...)
	return text
}

// draw draws the tab strip at width w and records each visible tab's start column, the first visible tab and the forward arrow's column.
// Each tab has a mark column, with the notch on the active tab, and its title at the lead column, and the active tab is highlighted. An
// arrow at each end with tabs out of view lights under the pointer, since a press on it scrolls the strip. The rule continues after the
// tabs, with one blank cell before it.
func (g *Tabs) draw(w int) string {
	t := g.theme
	g.spans, g.ahead = g.spans[:0], -1
	g.fitLabels(w)
	var sb strings.Builder
	x := 0
	if len(g.cards) > 0 {
		g.first = g.scrollFor(w)
	}
	dim := lipgloss.NewStyle().Foreground(t.TextDim)
	arrow := func(which int) lipgloss.Style {
		if g.hot == which {
			return lipgloss.NewStyle().Foreground(t.Accent).Bold(true)
		}
		return lipgloss.NewStyle().Foreground(t.Ice)
	}
	if g.first > 0 {
		sb.WriteString(arrow(arrowBack).Render(t.Glyphs.Back) + " ")
		x = g.backW()
	}
	forward := ansi.StringWidth(t.Glyphs.Forward)
	last := g.first
	for i := g.first; i < len(g.cards); i++ {
		after := 1
		if i+1 < len(g.cards) {
			after += forward
		}
		// A tab shows while it leaves room for the forward arrow, so every tab after it stays reachable. Only the active tab, on a strip too
		// narrow for it and the arrow, shows without that room
		if x+g.tabW(i)+after > w && (i != g.active || x+g.tabW(i)+1 > w) {
			break
		}
		mark := strings.Repeat(" ", ansi.StringWidth(t.Glyphs.Notch))
		seg := dim.Render(mark + " " + g.label(i) + " ")
		if i == g.active {
			tint := t.Steel
			if !t.Plain {
				tint = theme.Mix(t.Surface, t.Ice, 0.1)
			}
			base := lipgloss.NewStyle().Background(tint)
			seg = base.Foreground(t.Accent).Render(t.Glyphs.Notch) + base.Foreground(t.Text).Bold(true).Render(" "+g.label(i)+" ")
		}
		g.spans = append(g.spans, x)
		sb.WriteString(seg)
		x += g.tabW(i)
		last = i + 1
	}
	g.spans = append(g.spans, x)
	if last < len(g.cards) && x+forward <= w {
		g.ahead = x
		sb.WriteString(arrow(arrowAhead).Render(t.Glyphs.Forward))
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

// Hints returns the active tab buttons.
func (g *Tabs) Hints() []Hint { return hintsOf(g.current()) }
