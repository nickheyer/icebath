package wm

import (
	"encoding/json"
	"math"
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

// tabHead is the height above the active tab content (strip row plus space.InsetY padding).
const tabHead = 1 + space.InsetY

// Tabs hosts multiple cards behind a scrollable horizontal tab bar inside one frame.
type Tabs struct {
	title   string
	glyph   string
	cards   []Card
	active  int
	focused bool
	theme   theme.Theme
	spans   []int
	// first is the first visible tab index; start is the scroll target; revealed tracks the last auto-revealed tab.
	first, start, revealed int
	// ahead is the column of the forward scroll arrow, or -1 if no tabs overflow right.
	ahead int
	// hot is the hovered scroll arrow (arrowBack, arrowAhead, or 0).
	hot int
	// labels caches the fitted title variant for each tab.
	labels []string
	// wheel debounces strip wheel turns so trackpad inertia does not jump through multiple tabs at once.
	wheel struct {
		dir   int
		last  time.Time
		moved time.Time
	}
	// look tracks theme changes; drawn caches the rendered tab strip.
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

// Scroll arrow identifiers stored in Tabs.hot.
const (
	arrowBack = iota + 1
	arrowAhead
)

// NewTabs creates a Tabs container with title, glyph, and initial cards, flattening any nested Tabs.
func NewTabs(t theme.Theme, title, glyph string, cards ...Card) *Tabs {
	var flat []Card
	for _, c := range cards {
		leaves, _ := flattenTabs(c)
		flat = append(flat, leaves...)
	}
	return &Tabs{title: title, glyph: glyph, cards: flat, theme: t, ahead: -1, revealed: -1}
}

// SetTheme updates the tab strip theme and invalidates its render cache.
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

// Cards returns a copy of the contained tab cards in order.
func (g *Tabs) Cards() []Card { return append([]Card(nil), g.cards...) }

// tabsState persists the active tab key.
type tabsState struct {
	Tab string `json:"tab,omitempty"`
}

// State returns tabsState for persistence.
func (g *Tabs) State() any {
	c, _ := g.Active()
	if c == nil {
		return tabsState{}
	}
	return tabsState{Tab: keyOf(c)}
}

// SetState restores the active tab matching the saved key, if present.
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

// Active returns the currently selected tab card and its index.
func (g *Tabs) Active() (Card, int) {
	if len(g.cards) == 0 {
		return nil, -1
	}
	return g.cards[g.active], g.active
}

func (g *Tabs) Len() int { return len(g.cards) }

// Holds reports whether c is one of the tabs in g.
func (g *Tabs) Holds(c Card) bool {
	for _, held := range g.cards {
		if held == c {
			return true
		}
	}
	return false
}

// Select switches to tab i, clearing hover and updating focus on the old and new cards when the group is focused.
func (g *Tabs) Select(i int) tea.Cmd {
	if i < 0 || i >= len(g.cards) || i == g.active {
		return nil
	}
	var cmds []tea.Cmd
	hover(g.cards[g.active], -1, -1)
	_, cmd := g.cards[g.active].Update(FocusMsg{})
	cmds = append(cmds, cmd)
	g.active = i
	if g.focused {
		_, cmd = g.cards[i].Update(FocusMsg{Focused: true})
		cmds = append(cmds, cmd)
	}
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

// Raw reports whether the active tab handles all keys directly.
func (g *Tabs) Raw() bool { return raw(g.current()) }

// Answers reports whether the active tab handles action.
func (g *Tabs) Answers(action string) bool {
	if shown := g.current(); shown != nil {
		return answers(shown, action)
	}
	return true
}

// Awake reports whether the active tab requires ongoing frame ticks.
func (g *Tabs) Awake() bool { return wakes(g.current()) }

// Passes reports whether the active tab passes key k through while Raw.
func (g *Tabs) Passes(k tea.KeyPressMsg) bool { return passes(g.current(), k) }

// Tracks reports whether the active tab receives pointer motion events.
func (g *Tabs) Tracks() bool { return tracks(g.current()) }

func (g *Tabs) Status() string {
	if s, ok := g.current().(Statuser); ok {
		return s.Status()
	}
	return ""
}

// Cursor returns the active tab's cursor offset below the tab header.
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

// Origin forwards the content origin offset below the tab header to the active card.
func (g *Tabs) Origin(x, y int) {
	if o, ok := g.current().(Positioned); ok {
		o.Origin(x, y+tabHead)
	}
}

// Contexts returns the active tab's contexts followed by keys.Tabs (unless Raw).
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
		// Scroll the tab strip when wheeling over the header with overflow; otherwise forward to the active tab.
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
		g.focused = msg.Focused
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

// keep updates tab i to next only if tab i was not already replaced mid-Update.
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

// SheetArea adjusts the active tab's SheetArea below the tab header so sheets never overlap the tab strip.
func (g *Tabs) SheetArea(w, h int) Box {
	inner := Box{0, tabHead, w, max(h-tabHead, 0)}
	if s, ok := g.current().(SheetHolder); ok {
		a := s.SheetArea(inner.W, inner.H)
		a.Y += tabHead
		return a
	}
	return inner
}

// shiftMouse translates a mouse event into active-tab coordinates below the tab header.
func shiftMouse(msg tea.MouseMsg) tea.Msg {
	mo := msg.Mouse()
	mo.Y -= tabHead
	return relocate(msg, mo)
}

// Sweeps returns the text of the active tab below the tab header, which is furniture itself.
func (g *Tabs) Sweeps(y int, spans []Span) []Span {
	if y < tabHead {
		return spans
	}
	if card, ok := g.current().(Sweepable); ok {
		return card.Sweeps(y-tabHead, spans)
	}
	return append(spans, Span{0, math.MaxInt})
}

// SweepArea returns the rows the active tab scrolls its text in, below the tab header, or none when it scrolls no text.
func (g *Tabs) SweepArea() (top, bottom int) {
	if sc, ok := g.current().(SweepScroller); ok {
		top, bottom = sc.SweepArea()
		return top + tabHead, bottom + tabHead
	}
	return 0, 0
}

// SweepScroll scrolls the text of the active tab.
func (g *Tabs) SweepScroll(rows int) int {
	if sc, ok := g.current().(SweepScroller); ok {
		return sc.SweepScroll(rows)
	}
	return 0
}

// SweepRows returns rows of the active tab's text, counted from below the tab header.
func (g *Tabs) SweepRows(from, to int) []Swept {
	if sc, ok := g.current().(SweepScroller); ok {
		return sc.SweepRows(from-tabHead, to-tabHead)
	}
	return nil
}

// Grabs forwards pointer-grab checks below the tab header to the active tab.
func (g *Tabs) Grabs(x, y int) bool {
	return y >= tabHead && grabs(g.current(), x, y-tabHead)
}

// Hover updates scroll arrow hover and forwards pointer coordinates below the header (or -1, -1 when on the header).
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

// Wheels reports whether wheel events scroll the overflowing tab strip or an inner Wheeler pane.
func (g *Tabs) Wheels(x, y int) bool {
	if y < tabHead {
		return g.hidden()
	}
	return wheels(g.current(), x, y-tabHead)
}

// hidden reports whether any tabs are scrolled out of view at either end.
func (g *Tabs) hidden() bool {
	if len(g.spans) == 0 {
		return false
	}
	return g.first > 0 || g.first+len(g.spans)-1 < len(g.cards)
}

// arrowAt returns the scroll arrow at column x, or 0.
func (g *Tabs) arrowAt(x int) int {
	switch {
	case g.first > 0 && x >= 0 && len(g.spans) > 0 && x < g.spans[0]:
		return arrowBack
	case g.ahead >= 0 && x >= g.ahead && x < g.ahead+ansi.StringWidth(g.theme.Glyphs.Forward):
		return arrowAhead
	}
	return 0
}

// tabAt returns the tab index at column x, or -1.
func (g *Tabs) tabAt(x int) int {
	for i := 0; i+1 < len(g.spans); i++ {
		if x >= g.spans[i] && x < g.spans[i+1] {
			return g.first + i
		}
	}
	return -1
}

// tabW returns the rendered column width of tab i.
func (g *Tabs) tabW(i int) int {
	return ansi.StringWidth(g.theme.Glyphs.Notch) + 1 + ansi.StringWidth(g.label(i)) + 1
}

// label returns tab i's fitted title string.
func (g *Tabs) label(i int) string {
	if i < len(g.labels) {
		return g.labels[i]
	}
	return g.cards[i].Title()
}

// fitLabels picks the longest title variant for each tab that fits beside both scroll arrows.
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

// backW returns the width of the backward scroll arrow plus trailing space.
func (g *Tabs) backW() int { return ansi.StringWidth(g.theme.Glyphs.Back) + 1 }

// fitsThrough reports whether tabs [from, to] fit within w columns alongside any required scroll arrows.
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

// scrollFor computes the first visible tab index, scrolling minimally to keep the active tab visible.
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

// head returns the cached tab strip string for width w.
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

// draw renders the tab strip at width w, recording tab column spans and scroll arrow positions.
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
		// Ensure space remains for the forward arrow unless drawing the active tab on an ultra-narrow strip.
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

// Animate advances animations across all tabs and reports whether the active tab changed.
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

// Hints returns the active tab's bottom-border hints.
func (g *Tabs) Hints() []Hint { return hintsOf(g.current()) }
