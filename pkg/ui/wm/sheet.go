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

// SheetArmDelay is the grace period before keys and clicks reach a newly shown sheet or Guarded overlay.
const SheetArmDelay = 600 * time.Millisecond

// sheetBurstGap is the typing pause required before keys route to a sheet instead of its host card.
const sheetBurstGap = 300 * time.Millisecond

// SheetHolder restricts where attached sheets appear inside the card's content area.
type SheetHolder interface {
	SheetArea(w, h int) Box
}

// Fitter returns the desired content width and height within w by h.
type Fitter interface {
	FitIn(w, h int) (int, int)
}

// Guarded marks an overlay that delays key/click input during SheetArmDelay and active typing.
type Guarded interface {
	Guarded() bool
}

// SelfClosing marks an overlay or sheet that handles its own close key.
type SelfClosing interface {
	ClosesItself() bool
}

func closesItself(c Card) bool {
	s, ok := c.(SelfClosing)
	return ok && s.ClosesItself()
}

// sheetTickMsg triggers a redraw when a sheet arm delay expires.
type sheetTickMsg struct{}

// sheetTick schedules a redraw after after.
func sheetTick(after time.Duration) tea.Cmd {
	return tea.Tick(after, func(time.Time) tea.Msg { return sheetTickMsg{} })
}

// Attach queues sheet inside card's frame (or shows an overlay if card is not open), pulsing unfocused hosts.
func (m *Model) Attach(card, sheet Card) tea.Cmd {
	if card == nil || sheet == nil || m.sheetEntry(sheet) != nil {
		return nil
	}
	host := m.entryOf(card)
	if host == nil {
		return m.ShowOverlay(sheet)
	}
	s := m.newEntry(sheet, nil)
	s.host, s.of, s.shownAt = host, card, m.now()
	host.sheets = append(host.sheets, s)
	m.barGen++
	cmds := []tea.Cmd{sheet.Init()}
	if showing(host) == s {
		cmds = append(cmds, m.showSheet(host))
	}
	if host != m.focused() || showing(host) != s {
		cmds = append(cmds, m.attention(host, Pulse))
	}
	return tea.Batch(append(cmds, m.wake())...)
}

// showSheet activates host's front sheet and starts its arm delay timer.
func (m *Model) showSheet(host *entry) tea.Cmd {
	s := showing(host)
	if s == nil {
		return nil
	}
	s.shownAt, s.lastKey = m.now(), time.Time{}
	s.dirty = true
	return sheetTick(SheetArmDelay)
}

// Detach removes sheet from its host card and activates the next queued sheet.
func (m *Model) Detach(sheet Card) tea.Cmd {
	s := m.sheetEntry(sheet)
	if s == nil {
		return nil
	}
	host := s.host
	wasShowing := showing(host) == s
	i := slices.Index(host.sheets, s)
	host.sheets = slices.Delete(host.sheets, i, i+1)
	m.unpoint(s)
	m.barGen++
	cmds := []tea.Cmd{m.send(s, FocusMsg{})}
	if wasShowing && showing(host) != nil {
		cmds = append(cmds, m.showSheet(host))
	}
	if len(host.sheets) == 0 && host.urgency == Pulse {
		host.urgency = Calm
	}
	host.dirty = true
	return tea.Batch(append(cmds, m.wake())...)
}

// dropSheets removes all sheets on a closing host card, sending FocusMsg(false) and ClosedMsg.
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

// dropSheetsOf removes sheets attached by c on host and promotes the next remaining sheet.
func (m *Model) dropSheetsOf(host *entry, c Card) tea.Cmd {
	var cmds []tea.Cmd
	wasShowing := showing(host)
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
	if now := showing(host); now != nil && now != wasShowing {
		cmds = append(cmds, m.showSheet(host))
	}
	if len(kept) == 0 && host.urgency == Pulse {
		host.urgency = Calm
	}
	return tea.Batch(cmds...)
}

// Attached reports whether sheet is queued on any open card.
func (m *Model) Attached(sheet Card) bool { return m.sheetEntry(sheet) != nil }

// sheetEntry returns the entry for attached sheet c, or nil.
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

// allSheets returns all attached sheets across workspaces, active sheets first.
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

// showing returns the active sheet on e (matching the active tab when e holds Tabs), or nil.
func showing(e *entry) *entry {
	if e == nil || len(e.sheets) == 0 {
		return nil
	}
	if g, ok := e.card.(*Tabs); ok {
		active := g.current()
		for _, s := range e.sheets {
			if s.of == active {
				return s
			}
		}
		for _, s := range e.sheets {
			if s.of == e.card {
				return s
			}
		}
		return nil
	}
	return e.sheets[0]
}

// armed reports whether sheet s has cleared both SheetArmDelay and sheetBurstGap.
func (m *Model) armed(s *entry) bool {
	now := m.now()
	return now.Sub(s.shownAt) >= SheetArmDelay && now.Sub(s.lastKey) >= sheetBurstGap
}

// guards reports whether e implements Guarded and Guarded returns true.
func (m *Model) guards(e *entry) bool {
	g, ok := e.card.(Guarded)
	return ok && g.Guarded()
}

// overlayHeld reports whether a Guarded overlay is currently delaying keys, extending the burst guard.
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

// sheetFrame stores the frame rect, inner content rect, and visibility flag for an attached sheet.
type sheetFrame struct {
	frame, inner Box
	shows        bool
}

// sheetBoxes computes the active sheet's frame within content box c (respecting SheetHolder when roomy).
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

// sheetIn bottom-centers the active sheet inside area using its requested size.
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

// sheetDrawn reports whether sheet frame b is large enough to render a border.
func sheetDrawn(b Box) bool { return b.W >= 3 && b.H >= 3 }

// sheetLive returns the active sheet if its content is visible, or nil.
func (m *Model) sheetLive(e *entry) *entry {
	if s := showing(e); s != nil {
		if sf, ok := m.sheetAt(e); ok && sf.shows {
			return s
		}
	}
	return nil
}

// sheetAt returns the stage-coordinate sheetFrame for e, or false if hidden or too small.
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

// onSheet reports whether stage point (x, y) lies within e's active sheet frame.
func (m *Model) onSheet(e *entry, x, y int) bool {
	s, ok := m.sheetAt(e)
	return ok && s.frame.contains(x, y)
}

// SheetRows returns the height covered by card's active sheet within w by h, or 0 if none.
func (m *Model) SheetRows(card Card, w, h int) int {
	e := m.entryOf(card)
	s := showing(e)
	if s == nil || s.of != card && s.of != e.card {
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

// paintSheet renders e's active sheet (border, content, title label, and hints or arming notice).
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
	// Reserve corners and border padding on both ends.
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

// sheetLabel formats the sheet's top-border label with optional queue position and waiting suffix.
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

// sheetKey is the cache key for a sheet's top-border label.
type sheetKey struct {
	look, lang uint64
	title      string
	queued     int
	waiting    bool
	room       int
	lit        float64
}

// armingKey is the cache key for the sheet arming indicator.
type armingKey struct {
	look, lang uint64
}

// sheetCursor returns the screen-space cursor for e's armed active sheet, if any.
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

// sheetPress handles mouse clicks inside e's active sheet frame, respecting SheetArmDelay.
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

// sheetWheel forwards mouse wheel events over e's active sheet.
func (m *Model) sheetWheel(e *entry, msg tea.MouseWheelMsg, sx, sy int) (tea.Cmd, bool) {
	sf, ok := m.sheetAt(e)
	if !ok || !sf.frame.contains(sx, sy) {
		return nil, false
	}
	// Drop wheel events on collapsed glyph chips; clamp edge events to content.
	if !sf.shows {
		return nil, true
	}
	return m.forward(showing(e), msg), true
}

// FocusAttention focuses the oldest unfocused card or background tab with a waiting sheet, or an unfocused urgent card.
func (m *Model) FocusAttention() tea.Cmd {
	focused := m.focused()
	shownOnFocus := showing(focused)
	var best *entry
	for _, s := range m.allSheets() {
		if s != shownOnFocus && (best == nil || s.shownAt.Before(best.shownAt)) {
			best = s
		}
	}
	if best != nil {
		if best.of != nil {
			return m.Focus(best.of)
		}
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

// withSheets computes workspace lanes (flagging Blocked cards/sheets) and synthesizes a bar notice for unfocused sheets.
func (m *Model) withSheets(st Status) (Status, map[*Workspace]Lane) {
	if m.sheetLanes == nil {
		m.sheetLanes = map[*Workspace]Lane{}
	}
	lanes := m.sheetLanes
	clear(lanes)
	focused := m.focused()
	shownOnFocus := showing(focused)
	// Track the first waiting sheet not currently shown on the focused card.
	var first *entry
	waiting := 0
	for _, ws := range m.spaces {
		lane := Lane{Label: spaceLabelOf(ws, m.theme.Glyphs.Ellipsis)}
		for _, list := range [2][]*entry{ws.tiles, ws.floats} {
			for _, e := range list {
				if e.closing {
					continue
				}
				// Flag workspaces containing blocked cards.
				if signalOf(st, e.card) == Blocked {
					lane.Signal = Blocked
				}
				if len(e.sheets) == 0 {
					continue
				}
				for _, s := range e.sheets {
					if e == focused && s == shownOnFocus {
						continue
					}
					if first == nil {
						first = s
					}
					waiting++
					lane.Signal = Blocked
				}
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

// signalOf returns the app-reported Signal for c (or the highest signal among Tabs).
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

// sheetNote caches the bar notice text for an unfocused sheet.
type sheetNote struct {
	host, sheet, text string
}

// sheetNotice formats and caches the bar notice string for sheet s.
func (m *Model) sheetNotice(s *entry) string {
	host, sheet := s.host.card.Title(), s.card.Title()
	if c := &m.sheetNote; c.text == "" || c.host != host || c.sheet != sheet {
		*c = sheetNote{host: host, sheet: sheet, text: strings.TrimSpace(host) + ": " + sheet}
	}
	return m.sheetNote.text
}

// needsYou reports whether any unfocused card or inactive tab has a waiting sheet, or any unfocused card has non-Calm urgency.
func (m *Model) needsYou() bool {
	focused := m.focused()
	shownOnFocus := showing(focused)
	for _, ws := range m.spaces {
		for _, e := range ws.entries() {
			if e != focused && (len(e.sheets) > 0 || e.urgency != Calm) {
				return true
			}
			if e == focused {
				for _, s := range e.sheets {
					if s != shownOnFocus {
						return true
					}
				}
			}
		}
	}
	return false
}
