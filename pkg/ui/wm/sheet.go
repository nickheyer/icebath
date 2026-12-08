package wm

import (
	"image/color"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Quiet time after a sheet or a guarded overlay comes into view before keys and clicks reach it
const SheetArmDelay = 600 * time.Millisecond

// Gap a burst of typing must leave before keys reach a sheet instead of its card
const sheetBurstGap = 300 * time.Millisecond

// Card that gives the sheets it holds a part of its content, such as the rows above its prompt, in content coordinates
type SheetHolder interface {
	SheetArea(w, h int) Box
}

// Card that sizes itself to the room it is given, the content columns and rows it takes within w by h
type Fitter interface {
	FitIn(w, h int) (int, int)
}

// Overlay that, like a sheet, holds its answer keys back for a moment after it appears and while a burst of typing goes on
type Guarded interface {
	Guarded() bool
}

// Overlay or sheet that carries out its close key itself, a question declining and staying until its asker drops it
type SelfClosing interface {
	ClosesItself() bool
}

func closesItself(c Card) bool {
	s, ok := c.(SelfClosing)
	return ok && s.ClosesItself()
}

// Frame tick that repaints a sheet once its keys arm
type sheetTickMsg struct{}

// Tick that repaints after the guard of a sheet may have lapsed
func sheetTick(after time.Duration) tea.Cmd {
	return tea.Tick(after, func(time.Time) tea.Msg { return sheetTickMsg{} })
}

// Shows the sheet inside the frame of the card that asked for it, queued behind the sheets that card already holds, the card glowing while it
// is not focused. A card that is not open shows the sheet as an overlay
func (m *Model) Attach(card, sheet Card) tea.Cmd {
	if card == nil || sheet == nil || m.sheetEntry(sheet) != nil {
		return nil
	}
	host := m.entryOf(card)
	if host == nil {
		return m.ShowOverlay(sheet)
	}
	s := m.newEntry(sheet, nil)
	s.host, s.of = host, card
	host.sheets = append(host.sheets, s)
	m.barGen++
	cmds := []tea.Cmd{sheet.Init()}
	if len(host.sheets) == 1 {
		cmds = append(cmds, m.showSheet(host))
	}
	if host != m.focused() {
		cmds = append(cmds, m.attention(host, Pulse))
	}
	return tea.Batch(append(cmds, m.wake())...)
}

// Brings the first sheet of a card into view, its guard starting now
func (m *Model) showSheet(host *entry) tea.Cmd {
	s := host.sheets[0]
	s.shownAt, s.lastKey = m.now(), time.Time{}
	s.dirty = true
	return sheetTick(SheetArmDelay)
}

// Takes the sheet out of the card it sits in, the next one waiting there coming into view
func (m *Model) Detach(sheet Card) tea.Cmd {
	s := m.sheetEntry(sheet)
	if s == nil {
		return nil
	}
	host := s.host
	i := slices.Index(host.sheets, s)
	host.sheets = slices.Delete(host.sheets, i, i+1)
	m.unpoint(s)
	m.barGen++
	cmds := []tea.Cmd{m.send(s, FocusMsg{})}
	if i == 0 && len(host.sheets) > 0 {
		cmds = append(cmds, m.showSheet(host))
	}
	if len(host.sheets) == 0 && host.urgency == Pulse {
		host.urgency = Calm
	}
	host.dirty = true
	return tea.Batch(append(cmds, m.wake())...)
}

// Drops every sheet of a card that is closing, each told it lost its place
func (m *Model) dropSheets(host *entry) tea.Cmd {
	var cmds []tea.Cmd
	for _, s := range host.sheets {
		m.unpoint(s)
		cmds = append(cmds, m.send(s, FocusMsg{}), m.send(s, ClosedMsg{}))
	}
	host.sheets = nil
	m.barGen++
	return tea.Batch(cmds...)
}

// Drops the sheets attached for one card of the host, each told it lost its place, the next sheet left coming into view
func (m *Model) dropSheetsOf(host *entry, c Card) tea.Cmd {
	var cmds []tea.Cmd
	firstGone := len(host.sheets) > 0 && host.sheets[0].of == c
	kept := host.sheets[:0]
	for _, s := range host.sheets {
		if s.of != c {
			kept = append(kept, s)
			continue
		}
		m.unpoint(s)
		cmds = append(cmds, m.send(s, FocusMsg{}), m.send(s, ClosedMsg{}))
	}
	clear(host.sheets[len(kept):])
	host.sheets = kept
	m.barGen++
	if firstGone && len(kept) > 0 {
		cmds = append(cmds, m.showSheet(host))
	}
	if len(kept) == 0 && host.urgency == Pulse {
		host.urgency = Calm
	}
	return tea.Batch(cmds...)
}

// Whether the card waits as a sheet inside another card's frame
func (m *Model) Attached(sheet Card) bool { return m.sheetEntry(sheet) != nil }

// Entry of a sheet wherever it sits, nil when the card is no sheet
func (m *Model) sheetEntry(c Card) *entry {
	if c == nil {
		return nil
	}
	for _, ws := range m.spaces {
		for _, e := range ws.entries() {
			for _, s := range e.sheets {
				if s.card == c {
					return s
				}
			}
		}
	}
	return nil
}

// Every sheet of every workspace, those in view first and then the waiting ones, each workspace in order
func (m *Model) allSheets() []*entry {
	var shown, waiting []*entry
	for _, ws := range m.spaces {
		for _, e := range ws.entries() {
			for i, s := range e.sheets {
				if i == 0 {
					shown = append(shown, s)
				} else {
					waiting = append(waiting, s)
				}
			}
		}
	}
	return append(shown, waiting...)
}

// Sheet in view in the card, nil when it shows none
func showing(e *entry) *entry {
	if e == nil || len(e.sheets) == 0 {
		return nil
	}
	return e.sheets[0]
}

// Whether keys reach the sheet now: not right after it came into view, nor amid a burst of typing that went to its card
func (m *Model) armed(s *entry) bool {
	now := m.now()
	return now.Sub(s.shownAt) >= SheetArmDelay && now.Sub(s.lastKey) >= sheetBurstGap
}

// Whether the card of an overlay asks for the guard
func (m *Model) guards(e *entry) bool {
	g, ok := e.card.(Guarded)
	return ok && g.Guarded()
}

// Whether a guarded overlay holds its keys back now, every key held back extending the guard
func (m *Model) overlayHeld(e *entry) (bool, tea.Cmd) {
	if !m.guards(e) {
		return false, nil
	}
	if m.armed(e) {
		return false, nil
	}
	e.lastKey = m.now()
	return true, sheetTick(sheetBurstGap)
}

// sheetFrame describes where a card's visible sheet sits: its frame, its content box inside the border and inset, and whether the frame
// shows the sheet's content. A sheet frame too small for its border, its full inset and the sheet's minimum content shows only its glyph
// chip, and its content box is empty.
type sheetFrame struct {
	frame, inner Box
	shows        bool
}

// sheetBoxes places the card's visible sheet within the card's content box c, in c's coordinates. The sheet sits at the bottom of the
// card's SheetArea when the card gives one and the sheet shows its content there, and at the bottom of the whole content box otherwise.
func (m *Model) sheetBoxes(e *entry, c Box) sheetFrame {
	if h, ok := e.card.(SheetHolder); ok {
		a := h.SheetArea(c.W, c.H)
		area := Box{c.X + a.X, c.Y + a.Y, min(a.W, c.W-a.X), min(a.H, c.H-a.Y)}
		if !area.empty() {
			if sf := m.sheetIn(e, area); sf.shows {
				return sf
			}
		}
	}
	return m.sheetIn(e, c)
}

// sheetIn places the card's visible sheet at the bottom of an area inside the card's content box, in the sheet's requested size. The frame
// is centered in the area with an odd leftover column going to the right, and a frame wider or taller than the area is cut to the area's
// width or height. The card's content shows right up to the frame's border on every side.
func (m *Model) sheetIn(e *entry, area Box) sheetFrame {
	mx, my := m.insetX(), space.InsetY
	s := showing(e)
	roomW, roomH := max(area.W-2-2*mx, 1), max(area.H-2-2*my, 1)
	w, h := minSize(s.card)
	if f, ok := s.card.(Fitter); ok {
		w, h = f.FitIn(roomW, roomH)
	}
	if w <= 0 || w > roomW {
		w = roomW
	}
	h = max(h, 1)
	bw, bh := min(w+2+2*mx, area.W), min(h+2+2*my, area.H)
	b := Box{area.X + (area.W-bw)/2, area.Y + area.H - bh, bw, bh}
	out := sheetFrame{frame: b, shows: m.roomy(b.W, b.H, min(minContentW, w), min(minContentH, h))}
	if out.shows {
		out.inner = m.contentRect(b)
	}
	return out
}

// sheetDrawn reports whether a sheet's frame is large enough to draw its ring.
func sheetDrawn(b Box) bool { return b.W >= 3 && b.H >= 3 }

// sheetLive returns the card's visible sheet when that sheet shows its content, and nil when the card has no sheet or the sheet's frame
// shows only its glyph chip. Keys and the cursor reach only a live sheet, because a chip has nothing to answer.
func (m *Model) sheetLive(e *entry) *entry {
	if s := showing(e); s != nil {
		if sf, ok := m.sheetAt(e); ok && sf.shows {
			return s
		}
	}
	return nil
}

// sheetAt returns where the card's visible sheet sits, in stage coordinates. It reports false when the card has no visible sheet, when the
// card's frame shows only its glyph chip, or when the sheet frame is too small to draw.
func (m *Model) sheetAt(e *entry) (sheetFrame, bool) {
	f := e.frame()
	if showing(e) == nil || !m.shows(e, f) {
		return sheetFrame{}, false
	}
	s := m.sheetBoxes(e, m.contentRect(Box{0, 0, f.W, f.H}))
	for _, b := range []*Box{&s.frame, &s.inner} {
		b.X, b.Y = b.X+f.X, b.Y+f.Y
	}
	return s, sheetDrawn(s.frame)
}

// onSheet reports whether the stage point is on the card's visible sheet.
func (m *Model) onSheet(e *entry, x, y int) bool {
	s, ok := m.sheetAt(e)
	return ok && s.frame.contains(x, y)
}

// SheetRows returns the number of rows that the card's visible sheet covers at the bottom of the card's sheet area, for a content box w by
// h. It returns 0 when the card has no visible sheet. A card uses it to keep its last rows visible above the sheet. A group's tab is given
// its content under the strip, so the group's content box is that content and the strip's rows above it.
func (m *Model) SheetRows(card Card, w, h int) int {
	e := m.entryOf(card)
	if showing(e) == nil {
		return 0
	}
	if _, grouped := e.card.(*Tabs); grouped && e.card != card {
		h += tabHead
	}
	if s := m.sheetBoxes(e, Box{0, 0, w, h}); sheetDrawn(s.frame) {
		return s.frame.H
	}
	return 0
}

// paintSheet paints the card's visible sheet inside the card's face: a raised frame with the sheet's title and queue position, its
// content, and on its bottom edge the keys it answers or, while its keys are still blocked, a waiting line. A frame too small for its
// content shows only the sheet's glyph chip inside its ring.
func (m *Model) paintSheet(face screen, e *entry, c Box, sx, sy int, lit float64, focused bool) {
	s := showing(e)
	if s == nil {
		return
	}
	sf := m.sheetBoxes(e, c)
	b := sf.frame
	s.hints = s.hints[:0]
	if !sheetDrawn(b) {
		return
	}
	t := m.theme
	bg := t.Surface
	if !t.Plain {
		bg = theme.Mix(t.Surface, t.Ice, 0.06)
	}
	fill := uv.Cell{Content: " ", Width: 1, Style: uv.Style{Bg: bg}}
	face.FillArea(&fill, uv.Rect(b.X, b.Y, b.W, b.H))
	rim := theme.Mix(t.Steel, t.Pulse, 0.35+0.65*lit)
	if t.Plain {
		rim = t.Text
	}
	m.perimeter(b.X, b.Y, b.W, b.H, func(px, py int, ch string) {
		m.put(face, px, py, ch, uv.Style{Fg: rim, Bg: bg})
	})
	if !sf.shows {
		glyph := glyphOf(s.card, t)
		px, py := m.insetX(), space.InsetY
		if gw := ansi.StringWidth(glyph); gw > 0 && b.W-2-2*px >= gw && b.H-2-2*py >= 1 {
			fg := theme.Mix(t.TextDim, t.Pulse, 0.5+0.5*lit)
			m.put(face, b.X+1+px+(b.W-2-2*px-gw)/2, b.Y+1+py+(b.H-2-2*py-1)/2, glyph, uv.Style{Fg: fg, Bg: bg})
		}
		return
	}
	in := sf.inner
	buf := m.content(s, in.W, in.H, (1-lit)*contentDim, sy+in.Y)
	buf.Draw(face, uv.Rect(in.X, in.Y, in.W, in.H))
	// The label and the waiting line each get the edge's width minus its corners and line cells
	room := b.W - 2*edgeLead
	key := sheetKey{look: m.look, lang: lang.Version(), title: s.card.Title(), queued: len(e.sheets), waiting: !focused, room: room, lit: lit}
	e.chrome.sheet.of(m, key, func() string { return m.sheetLabel(key, bg) }).draw(face, b.X+edgeLead, b.Y)
	switch {
	case !focused:
	case !m.armed(s):
		arming := e.chrome.arming.of(m, armingKey{look: m.look, lang: lang.Version()}, func() string {
			base := lipgloss.NewStyle().Background(bg)
			return base.Render(" ") + base.Foreground(t.TextDim).Italic(true).Render(lang.T("One moment")) + base.Render(" ")
		})
		if arming.width <= room {
			arming.draw(face, b.X+edgeLead, b.Y+b.H-1)
		}
	default:
		m.paintHints(face, s, b.X, b.Y+b.H-1, sx, b.W)
	}
}

// sheetLabel returns the label on a sheet's top edge for the key: the flag and the sheet's title with the queue position and the waiting
// word after it, and a blank at each end. A label too wide for the room drops the waiting word, then the queue position, and is left out
// when even the title does not fit whole.
func (m *Model) sheetLabel(key sheetKey, bg color.Color) string {
	t := m.theme
	base := lipgloss.NewStyle().Background(bg)
	queue, waiting := "", ""
	if key.queued > 1 {
		queue = " · " + lang.T("%d of %d", 1, key.queued)
	}
	if key.waiting {
		waiting = " · " + lang.T("waiting")
	}
	for _, title := range []string{key.title + queue + waiting, key.title + queue, key.title} {
		text := t.Glyphs.Flag + " " + title
		if ansi.StringWidth(text)+2 <= key.room {
			return base.Render(" ") + base.Foreground(theme.Mix(t.TextDim, t.Pulse, 0.5+0.5*key.lit)).Bold(true).Render(text) + base.Render(" ")
		}
	}
	return ""
}

// What the label of the sheet in view in a card is drawn from: the theme, the language, the sheet's title, how many sheets wait in the
// card, whether the card waits outside the focus, the room on the sheet's top edge and how lit its card is
type sheetKey struct {
	look, lang uint64
	title      string
	queued     int
	waiting    bool
	room       int
	lit        float64
}

// What the line a sheet shows while it holds its keys back is drawn from
type armingKey struct {
	look, lang uint64
}

// sheetCursor returns the cursor for the focused card's visible sheet, in screen space, and true when the sheet takes the keys. It reports
// false while the sheet still delays its keys, shows only its glyph chip, or the card has no sheet.
func (m *Model) sheetCursor(e *entry) (*tea.Cursor, bool) {
	s := m.sheetLive(e)
	if s == nil || !m.armed(s) {
		return nil, false
	}
	sf, _ := m.sheetAt(e)
	cz, has := s.card.(Cursorer)
	if !has {
		return nil, true
	}
	c := cz.Cursor()
	if c == nil {
		return nil, true
	}
	in := sf.inner
	y := c.Y - s.over.shift()
	if c.X < 0 || y < 0 || c.X >= in.W || y >= in.H {
		return nil, true
	}
	out := *c
	out.X, out.Y = in.X+c.X, in.Y+y+barHeight
	return &out, true
}

// sheetPress handles a mouse press at a stage point on a card with a visible sheet. A click on the sheet's content or on a key on its
// bottom edge goes to the sheet, except while the sheet's guard is active, and a left press on a control that the sheet grabs, such as
// its scrollbar's thumb, sends it every move until the button comes up. A click elsewhere on the sheet's frame only focuses the card. It
// reports whether the point is on the sheet's frame.
func (m *Model) sheetPress(e *entry, msg tea.MouseClickMsg, sx, sy int) (tea.Cmd, bool) {
	sf, ok := m.sheetAt(e)
	b := sf.frame
	if !ok || !b.contains(sx, sy) {
		return nil, false
	}
	s := showing(e)
	focus := m.focusEntry(e)
	if m.now().Sub(s.shownAt) < SheetArmDelay {
		return focus, true
	}
	if sy == b.Y+b.H-1 && msg.Button == tea.MouseLeft {
		if id := m.hintAt(s, sx); id != "" {
			return tea.Batch(focus, m.fireAt(s, id)), true
		}
	}
	in := sf.inner
	if !in.contains(sx, sy) {
		return focus, true
	}
	if msg.Button == tea.MouseLeft && m.grabsAt(s, sx-in.X, sy-in.Y) {
		m.held = s
	}
	return tea.Batch(focus, m.forward(s, msg)), true
}

// sheetWheel sends a wheel turn over a sheet's frame to the sheet, in the sheet's content coordinates. It reports whether the point is on
// the sheet's frame.
func (m *Model) sheetWheel(e *entry, msg tea.MouseWheelMsg, sx, sy int) (tea.Cmd, bool) {
	sf, ok := m.sheetAt(e)
	if !ok || !sf.frame.contains(sx, sy) {
		return nil, false
	}
	// A chip has no content to scroll, and a wheel over the border or the inset scrolls the content at its nearest cell
	if !sf.shows {
		return nil, true
	}
	return m.forward(showing(e), msg), true
}

// Focuses the card a sheet waits in, the sheets in view first and the oldest first, then a card that glows for attention, skipping the focused card
func (m *Model) FocusAttention() tea.Cmd {
	focused := m.focused()
	var best *entry
	for _, s := range m.allSheets() {
		if s.host != focused && (best == nil || s.shownAt.Before(best.shownAt)) {
			best = s
		}
	}
	if best != nil {
		return m.focusEntry(best.host)
	}
	for _, ws := range m.spaces {
		for _, e := range ws.entries() {
			if e != focused && e.urgency != Calm {
				return m.focusEntry(e)
			}
		}
	}
	return m.nudge()
}

// withSheets returns the status with the spaces' lanes. A space with a card the app reports waiting, or with a sheet waiting outside the
// focused card, reads as blocked. Unless the app raised a notice, the notice shows the first waiting card and sheet with the count waiting
// behind them. It runs each time the bar is laid out, and reuses one lane map.
func (m *Model) withSheets(st Status) (Status, map[*Workspace]Lane) {
	if m.sheetLanes == nil {
		m.sheetLanes = map[*Workspace]Lane{}
	}
	lanes := m.sheetLanes
	clear(lanes)
	focused := m.focused()
	// The first sheet in view in a card other than the focused one, in the order of the spaces and their cards, and how many sheets wait
	// in such cards
	var first *entry
	waiting := 0
	for _, ws := range m.spaces {
		lane := Lane{Label: spaceLabelOf(ws, m.theme.Glyphs.Ellipsis)}
		for _, list := range [2][]*entry{ws.tiles, ws.floats} {
			for _, e := range list {
				if e.closing {
					continue
				}
				// A space flags a card in it that waits on the user. What works and what finished the session entries say
				if signalOf(st, e.card) == Blocked {
					lane.Signal = Blocked
				}
				if e == focused || len(e.sheets) == 0 {
					continue
				}
				if first == nil {
					first = e.sheets[0]
				}
				waiting += len(e.sheets)
				lane.Signal = Blocked
			}
		}
		if lane != (Lane{}) {
			lanes[ws] = lane
		}
	}
	if first != nil && st.Notice.Text == "" {
		st.Notice = Notice{Text: m.sheetNotice(first), Signal: Blocked, More: waiting - 1, Action: "window.attention"}
	}
	return st, lanes
}

func spaceLabelOf(ws *Workspace, ell string) string {
	if ws == nil || ws.focus == nil {
		return ""
	}
	c := ws.focus.card
	if g, ok := c.(*Tabs); ok && len(g.cards) > 0 && g.active >= 0 && g.active < len(g.cards) {
		c = g.cards[g.active]
	}
	if s, ok := c.(SpaceLabeler); ok {
		if label := strings.TrimSpace(s.SpaceLabel()); label != "" {
			if ansi.StringWidth(label) > 14 {
				return ansi.Truncate(label, 14, ell)
			}
			return label
		}
	}
	return ""
}

// Signal the app reports for the card, the strongest of its tabs for a tab group
func signalOf(st Status, c Card) Signal {
	if g, grouped := c.(*Tabs); grouped {
		var out Signal
		for _, tab := range g.cards {
			out = max(out, st.Cards[tab])
		}
		return out
	}
	return st.Cards[c]
}

// Words of the waiting item a sheet makes, with the titles of the card and the sheet they were made from
type sheetNote struct {
	host, sheet, text string
}

// Words of the waiting item the sheet makes, its card and its own title, made again only once either title changed
func (m *Model) sheetNotice(s *entry) string {
	host, sheet := s.host.card.Title(), s.card.Title()
	if c := &m.sheetNote; c.text == "" || c.host != host || c.sheet != sheet {
		*c = sheetNote{host: host, sheet: sheet, text: strings.TrimSpace(host) + ": " + sheet}
	}
	return m.sheetNote.text
}

// Whether a card other than the focused one waits on the user, with a sheet or a glow
func (m *Model) needsYou() bool {
	focused := m.focused()
	for _, ws := range m.spaces {
		for _, e := range ws.entries() {
			if e != focused && (len(e.sheets) > 0 || e.urgency != Calm) {
				return true
			}
		}
	}
	return false
}
