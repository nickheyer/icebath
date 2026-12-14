package wm

import (
	"image/color"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/anim"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wheel"
)

// noteState tracks whether the user has seen a notification.
type noteState uint8

const (
	// noteShowing is actively displayed as a toast.
	noteShowing noteState = iota
	// noteUnseen is unread and counted by the bell badge.
	noteUnseen
	// noteSeen has been viewed in the tray or dismissed.
	noteSeen
)

// maxNotes caps the notification history length (oldest entries are dropped first).
const maxNotes = 200

// note is a logged notification entry with cached tray row rendering.
type note struct {
	text  string
	level Level
	at    time.Time
	state noteState
	drawn noteLook
}

// record appends a notification and trims the log to maxNotes.
func (m *Model) record(n *note) {
	m.notes = append(m.notes, n)
	if over := len(m.notes) - maxNotes; over > 0 {
		m.notes = slices.Delete(m.notes, 0, over)
	}
	m.notesRev++
}

// removeNote deletes n from the notification log.
func (m *Model) removeNote(n *note) {
	if i := slices.Index(m.notes, n); i >= 0 {
		m.notes = slices.Delete(m.notes, i, i+1)
		m.notesRev++
		m.owed = true
	}
}

// seeAll marks all logged notifications as seen.
func (m *Model) seeAll() {
	for _, n := range m.notes {
		n.state = noteSeen
	}
	m.owed = true
}

// unseen returns the count and highest severity among unread notifications.
func (m *Model) unseen() (int, Level) {
	count, worst := 0, Info
	for _, n := range m.notes {
		if n.state == noteUnseen {
			count++
			worst = max(worst, n.level)
		}
	}
	return count, worst
}

// Unseen returns the number of unread notifications.
func (m *Model) Unseen() int {
	count, _ := m.unseen()
	return count
}

// Silenced reports whether toast popups are suppressed.
func (m *Model) Silenced() bool { return m.silenced }

func (m *Model) silenceLiveToasts() {
	for _, t := range m.liveToasts() {
		m.dismissToast(t, toastTaken)
	}
}

// ToggleSilence toggles toast popups while still logging notifications and updating the bell count; persisted with the layout.
func (m *Model) ToggleSilence() tea.Cmd {
	m.silenced = !m.silenced
	if m.silenced {
		m.silenceLiveToasts()
	}
	m.reshape()
	m.owed = true
	return m.wake()
}

// silenceTitle returns the localized palette label for the silence toggle.
func (m *Model) silenceTitle() string {
	if m.silenced {
		return lang.Copy("command", "notify.silence", "undo", "Unsilence notifications")
	}
	return lang.Copy("command", "notify.silence", "title", "Silence notifications")
}

// ClearNotifications removes all notifications, dismisses active toasts, and closes the tray.
func (m *Model) ClearNotifications() tea.Cmd {
	for _, t := range m.liveToasts() {
		m.dismissToast(t, toastTaken)
	}
	clear(m.notes)
	m.notes = m.notes[:0]
	m.notesRev++
	m.owed = true
	return tea.Batch(m.closeTray(), m.wake())
}

// bellMost caps the numeric bell badge before displaying "99+".
const bellMost = 99

// bellCount formats the bell badge count, capping at "99+" and returning "" for 0.
func bellCount(n int) string {
	switch {
	case n <= 0:
		return ""
	case n > bellMost:
		return strconv.Itoa(bellMost) + "+"
	}
	return strconv.Itoa(n)
}

// bellGlyph returns the active or muted bell icon.
func (m *Model) bellGlyph() string {
	if m.silenced {
		return m.theme.Glyphs.Muted
	}
	return m.theme.Glyphs.Bell
}

// bellWidth returns the maximum bell badge width including margins and worst-case count.
func (m *Model) bellWidth() int {
	g := m.theme.Glyphs
	return 1 + max(ansi.StringWidth(g.Bell), ansi.StringWidth(g.Muted)) + 1 + len(bellCount(bellMost+1)) + 1
}

// bellActualWidth returns the current bell badge width for the active unseen count.
func (m *Model) bellActualWidth() int {
	w := 1 + ansi.StringWidth(m.bellGlyph()) + 1
	if count, _ := m.unseen(); count > 0 {
		w += 1 + len(bellCount(count))
	}
	return w
}

// bellSlot returns the bar width reserved for the bell, or 0 if cut.
func (m *Model) bellSlot() int {
	if m.cut().bell {
		return 0
	}
	return m.bellActualWidth()
}

// bellSlotX returns the starting column of the bell slot.
func (m *Model) bellSlotX() int { return m.width - m.edgeX() - m.bellSlot() }

// bellBox returns the bell's column and width on the bar, or (0, 0) if hidden or out of room.
func (m *Model) bellBox() (x, w int) {
	if m.cut().bell {
		return 0, 0
	}
	w = m.bellActualWidth()
	if x = m.width - m.edgeX() - w; x < 0 {
		return 0, 0
	}
	return x, w
}

// paintBell renders the notification bell badge and unseen count unless covered by the open search field.
func (m *Model) paintBell(buf screen) {
	x, w := m.bellBox()
	if w == 0 || m.underField(x, x+w) {
		return
	}
	t := m.theme
	count, worst := m.unseen()
	st := uv.Style{Fg: t.TextDim, Bg: t.Bg}
	switch {
	case m.hot.kind == barBell:
		st.Attrs |= uv.AttrBold
		if !t.Plain {
			st.Bg = theme.Mix(t.Bg, t.Steel, 0.4)
		}
	case m.tray.on:
		st.Bg = m.chipTint()
	}
	mark := st
	if count > 0 {
		mark.Fg, mark.Attrs = t.Text, mark.Attrs|uv.AttrBold
	}
	x = m.write(buf, x, 0, " ", flat(st))
	x = m.write(buf, x, 0, m.bellGlyph(), flat(mark))
	if count > 0 {
		_, fg := levelLook(worst, t)
		x = m.write(buf, x, 0, " ", flat(st))
		x = m.write(buf, x, 0, bellCount(count), flat(uv.Style{Fg: fg, Bg: st.Bg, Attrs: uv.AttrBold}))
	}
	m.write(buf, x, 0, " ", flat(st))
}

// trayItemExtra is horizontal padding plus close icon around each tray item; trayExtra includes the scrollbar rail.
const (
	trayItemExtra = 4
	trayExtra     = trayItemExtra + space.Rail
)

// trayPart identifies the hit-testable region inside the notification tray.
type trayPart int

const (
	trayNone trayPart = iota
	// trayFrame is the tray border, padding, or empty space.
	trayFrame
	trayClose
	trayItem
	trayButton
	trayRail
)

// trayHot identifies the hovered tray element and associated note or action.
type trayHot struct {
	part trayPart
	note *note
	id   string
}

// trayState stores the notification tray's visibility, scroll position, scrollbar grip, and render caches.
type trayState struct {
	on      bool
	fade    anim.Value
	top     int
	grip    render.Grip
	hot     trayHot
	ticks   int
	frame   entry
	laid    trayLaid
	empty   []strip[trayEmptyKey]
	buttons strip[trayButtonsKey]
	rail    railCells
	turns   *wheel.Wheel
}

// trayFit describes the computed geometry and visibility of the notification tray.
type trayFit struct {
	frame, content     Box
	lead, textW, itemW int
	total, rows        int
	chip               bool
}

// trayFit computes the notification tray bounds beneath the bell, falling back to a compact icon chip or hiding on tiny screens.
func (m *Model) trayFit() trayFit {
	f := trayFit{lead: m.markLead(), textW: m.noteWidth(trayExtra)}
	f.itemW = f.lead + f.textW + trayItemExtra
	if len(m.notes) == 0 {
		f.total = len(m.trayEmpty(f.textW))
	} else {
		f.total = len(m.trayRows(f.lead, f.textW))
	}
	px, py := m.insetX(), space.InsetY
	st := m.stage()
	room := m.width - 2*m.edgeX()
	w, h := f.itemW+space.Rail+2*px+2, min(f.total+2*py+2, st.H)
	if w > room || !m.roomy(w, h, minContentW, 1) {
		w, h, f.chip = ansi.StringWidth(m.bellGlyph())+2*px+2, 1+2*py+2, true
	}
	if w > room || h > st.H {
		f.frame, f.content, f.rows, f.chip = Box{}, Box{}, 0, false
		m.tray.top = 0
		return f
	}
	f.frame = Box{X: m.width - m.edgeX() - w, Y: barHeight + st.Y, W: w, H: h}
	if !f.chip {
		f.content = m.contentRect(f.frame)
		f.rows = f.content.H
	}
	m.tray.top = min(max(m.tray.top, 0), max(f.total-f.rows, 0))
	return f
}

// trayScrollbar builds the Scrollbar state for the tray.
func (m *Model) trayScrollbar(f trayFit) render.Scrollbar {
	return m.tray.grip.On(render.Scrollbar{Height: f.rows, Total: f.total, Offset: m.tray.top, Visible: f.rows})
}

// onTrayRail reports whether (x, y) is on the tray scrollbar rail.
func onTrayRail(f trayFit, x, y int) bool {
	return f.content.contains(x, y) && f.total > f.rows && x >= f.content.X+f.content.W-space.Rail
}

// trayRow represents one content row in the tray (a text line, timestamp, or gap).
type trayRow struct {
	// note is nil for spacer rows.
	note *note
	// line is the wrapped line index, or -1 for the relative timestamp row.
	line int
}

// trayLaidKey is the cache key for tray row layout.
type trayLaidKey struct {
	rev         uint64
	lead, textW int
}

// trayLaid caches computed tray rows.
type trayLaid struct {
	ok   bool
	key  trayLaidKey
	rows []trayRow
}

// trayRows builds the tray row list newest-first with wrapped text, timestamps, and gaps.
func (m *Model) trayRows(lead, textW int) []trayRow {
	l := &m.tray.laid
	key := trayLaidKey{rev: m.notesRev, lead: lead, textW: textW}
	if l.ok && l.key == key {
		return l.rows
	}
	clear(l.rows)
	l.ok, l.key, l.rows = true, key, l.rows[:0]
	for i := len(m.notes) - 1; i >= 0; i-- {
		n := m.notes[i]
		if i < len(m.notes)-1 {
			for range space.Gap {
				l.rows = append(l.rows, trayRow{})
			}
		}
		for line := range m.noteLines(n, textW) {
			l.rows = append(l.rows, trayRow{note: n, line: line})
		}
		l.rows = append(l.rows, trayRow{note: n, line: -1})
	}
	return l.rows
}

// noteLook caches wrapped text lines and rendered normal/hovered strips for a note.
type noteLook struct {
	textW int
	lines []string
	rows  [2][]strip[noteKey]
	time  [2]strip[noteKey]
}

// noteKey is the render cache key for a single tray note row.
type noteKey struct {
	look        uint64
	lead, width int
	label       string
}

// noteLines wraps n.text to textW columns, caching the result.
func (m *Model) noteLines(n *note, textW int) []string {
	d := &n.drawn
	if d.lines == nil || d.textW != textW {
		d.textW, d.lines = textW, wrapNote(n.text, textW)
		d.rows = [2][]strip[noteKey]{}
	}
	return d.lines
}

// litBg returns the background color for a hovered tray item.
func (m *Model) litBg() color.Color {
	t := m.theme
	if t.Plain {
		return t.Steel
	}
	return theme.Mix(t.Surface, t.Ice, 0.1)
}

// noteRow renders and caches a single text or timestamp row for a notification.
func (m *Model) noteRow(r trayRow, f trayFit, lit bool) *strip[noteKey] {
	n, d := r.note, &r.note.drawn
	t := m.theme
	at, bg, fg := 0, color.Color(t.Surface), color.Color(t.Text)
	if lit {
		at, bg = 1, m.litBg()
		fg = t.On(bg)
	}
	base := lipgloss.NewStyle().Background(bg)
	key := noteKey{look: m.look, lead: f.lead, width: f.itemW}
	if r.line < 0 {
		key.label = strs.Relative(n.at)
		return d.time[at].of(m, key, func() string {
			return base.Render(strings.Repeat(" ", 1+f.lead)) + base.Foreground(t.Over(bg, t.TextDim)).Render(key.label) +
				base.Render(strings.Repeat(" ", max(f.itemW-1-f.lead-ansi.StringWidth(key.label), 0)))
		})
	}
	lines := m.noteLines(n, f.textW)
	if len(d.rows[at]) != len(lines) {
		d.rows[at] = make([]strip[noteKey], len(lines))
	}
	return d.rows[at][r.line].of(m, key, func() string {
		head := base.Render(strings.Repeat(" ", 1+f.lead))
		if r.line == 0 {
			glyph, mark := levelLook(n.level, t)
			head = base.Render(" ") + base.Foreground(t.Over(bg, mark)).Bold(true).Render(glyph) +
				base.Render(strings.Repeat(" ", max(f.lead-ansi.StringWidth(glyph), 0)))
		}
		line := lines[r.line]
		return head + base.Foreground(fg).Render(line) + base.Render(strings.Repeat(" ", max(f.itemW-1-f.lead-ansi.StringWidth(line), 0)))
	})
}

// trayEmptyKey is the render cache key for the empty-tray message.
type trayEmptyKey struct {
	look, lang uint64
	width      int
}

// trayEmpty renders and caches the wrapped empty-tray message.
func (m *Model) trayEmpty(width int) []strip[trayEmptyKey] {
	key := trayEmptyKey{look: m.look, lang: lang.Version(), width: width}
	tr := &m.tray
	if len(tr.empty) > 0 && !tr.empty[0].stale(key) {
		return tr.empty
	}
	st := lipgloss.NewStyle().Background(m.theme.Surface).Foreground(m.theme.TextDim)
	lines := wrapNote(lang.T("No notifications yet."), width)
	tr.empty = slices.Grow(tr.empty[:0], len(lines))[:len(lines)]
	for i, line := range lines {
		text := st.Render(line)
		tr.empty[i].set(m, key, text, ansi.StringWidth(text))
	}
	return tr.empty
}

// railCells caches rendered scrollbar cells for a given Scrollbar state and theme.
type railCells struct {
	ok    bool
	at    render.Scrollbar
	look  uint64
	cells []strip[uint64]
}

// of returns cached scrollbar cells, rebuilding when state or theme changes and backfilling Surface background.
func (r *railCells) of(m *Model, bar render.Scrollbar) []strip[uint64] {
	if r.ok && r.look == m.look && r.at.Same(bar) {
		return r.cells
	}
	r.ok, r.at, r.look = true, bar, m.look
	col := bar.Column(m.theme)
	r.cells = slices.Grow(r.cells[:0], len(col))[:len(col)]
	for i, text := range col {
		r.cells[i].set(m, m.look, text, ansi.StringWidth(text))
		for j := range r.cells[i].cells {
			if c := &r.cells[i].cells[j]; c.Style.Bg == nil {
				c.Style.Bg = m.theme.Surface
			}
		}
	}
	return r.cells
}

// trayRailCells returns rendered scrollbar cells for the tray.
func (m *Model) trayRailCells(f trayFit) []strip[uint64] {
	return m.tray.rail.of(m, m.trayScrollbar(f))
}

// edgeButton defines a bottom-border action button on the notification tray.
type edgeButton struct {
	id, label, chord string
	x0, x1           int
}

// trayTyped reports whether digits pass through to a text-input window beneath the tray.
func (m *Model) trayTyped() bool {
	under := m.overlay
	if under == nil {
		under = m.focused()
	}
	return under != nil && TakesText(under.card)
}

// trayButtons builds bottom-border action buttons (Clear, Silence/Unsilence) that fit within width w.
func (m *Model) trayButtons(w int) []edgeButton {
	var out []edgeButton
	if len(m.notes) > 0 {
		out = append(out, edgeButton{id: "notify.clear", label: lang.T("Clear")})
	}
	silence := lang.T("Silence")
	if m.silenced {
		silence = lang.T("Unsilence")
	}
	out = append(out, edgeButton{id: "notify.silence", label: silence})
	if !m.trayTyped() {
		for i := range out {
			out[i].chord = string(buttonDigits[i])
		}
	}
	span := func(b edgeButton) int {
		width := ansi.StringWidth(b.label) + 2
		if b.chord != "" {
			width += ansi.StringWidth(b.chord) + 1
		}
		return width
	}
	total := func() int {
		n := 0
		for _, b := range out {
			n += span(b)
		}
		return n
	}
	room := w - 2*edgeLead - 2
	for len(out) > 0 && total() > room {
		out = out[:len(out)-1]
	}
	x := edgeLead + 1
	for i := range out {
		out[i].x0 = x
		x += span(out[i])
		out[i].x1 = x
	}
	return out
}

// trayButtonsKey is the render cache key for tray bottom-border buttons.
type trayButtonsKey struct {
	look, lang           uint64
	w                    int
	silenced, any, keyed bool
	hot                  string
}

// paintTrayButtons renders bottom-border buttons onto the tray frame.
func (m *Model) paintTrayButtons(face screen, f trayFit) {
	buttons := m.trayButtons(f.frame.W)
	if len(buttons) == 0 {
		return
	}
	tr := &m.tray
	key := trayButtonsKey{look: m.look, lang: lang.Version(), w: f.frame.W, silenced: m.silenced, any: len(m.notes) > 0, keyed: !m.trayTyped()}
	if tr.hot.part == trayButton {
		key.hot = tr.hot.id
	}
	tr.buttons.of(m, key, func() string {
		t := m.theme
		base := lipgloss.NewStyle().Background(t.Surface)
		chord := base.Foreground(theme.Mix(t.TextDim, t.Surface, 0.45))
		var sb strings.Builder
		sb.WriteString(base.Render(" "))
		for _, b := range buttons {
			st := base.Foreground(t.TextDim)
			if b.id == key.hot {
				st = base.Foreground(t.Text)
			}
			if b.chord == "" {
				sb.WriteString(st.Render(" " + b.label + " "))
				continue
			}
			sb.WriteString(st.Render(" "+b.label) + chord.Render(" "+b.chord) + st.Render(" "))
		}
		sb.WriteString(base.Render(" "))
		return sb.String()
	}).draw(face, edgeLead, f.frame.H-1)
}

// paintTray renders the notification tray (or compact bell chip) with alpha blending.
func (m *Model) paintTray() {
	tr := &m.tray
	alpha := stepped(tr.fade.Pos, fadeSteps)
	if alpha <= 0 {
		return
	}
	f := m.trayFit()
	b := f.frame
	if b.W < 3 || b.H < 3 {
		return
	}
	t := m.theme
	face := m.face(b.W, b.H)
	key := ringKey{look: m.look, w: b.W, h: b.H, lit: 1, hover: flag(tr.hot.part != trayNone), head: -1, spot: -1}
	ring := &tr.frame.chrome.ring
	if !ring.ok || ring.key != key {
		ring.colors, ring.key, ring.ok = m.ringColors(ring.colors, key), key, true
	}
	k := 0
	m.perimeter(0, 0, b.W, b.H, func(px, py int, ch string) {
		m.put(face, px, py, ch, uv.Style{Fg: ring.colors[k], Bg: t.Surface})
		k++
	})
	if f.chip {
		m.paintChip(face, m.bellGlyph(), b.W, b.H, 1)
		m.stamp(face, placed{x: b.X, y: b.Y, w: b.W, h: b.H, alpha: alpha})
		return
	}
	end := b.W - edgeLead
	if closeShows(b.W, true) {
		end -= closeW + 2 + edgeGap
		m.paintClose(face, Box{W: b.W, H: b.H}, tr.hot.part == trayClose, 1)
	}
	m.paintTitle(face, &tr.frame, lang.T("Notifications"), end-edgeLead, 1)
	m.paintTrayRows(face, f)
	m.paintTrayButtons(face, f)
	m.stamp(face, placed{x: b.X, y: b.Y, w: b.W, h: b.H, alpha: alpha})
}

// paintTrayRows renders visible notification rows, hover close icon, and scrollbar inside the tray.
func (m *Model) paintTrayRows(face screen, f trayFit) {
	tr := &m.tray
	t := m.theme
	ox, oy := f.content.X-f.frame.X, f.content.Y-f.frame.Y
	if len(m.notes) == 0 {
		for i, s := range m.trayEmpty(f.textW) {
			if i < f.rows {
				s.draw(face, ox+1+f.lead, oy+i)
			}
		}
		return
	}
	rows := m.trayRows(f.lead, f.textW)
	var hot *note
	if tr.hot.part == trayItem {
		hot = tr.hot.note
	}
	for i := 0; i < f.rows && tr.top+i < len(rows); i++ {
		r := rows[tr.top+i]
		if r.note == nil {
			continue
		}
		lit := r.note == hot
		m.noteRow(r, f, lit).draw(face, ox, oy+i)
		if lit && (r.line == 0 || i == 0) {
			st := uv.Style{Fg: t.Alarm, Bg: m.litBg(), Attrs: uv.AttrBold}
			if t.Plain {
				st.Fg = t.Text
			}
			m.put(face, ox+f.itemW-1-ansi.StringWidth(t.Glyphs.Close), oy+i, t.Glyphs.Close, st)
		}
	}
	if f.total > f.rows {
		cells := m.trayRailCells(f)
		for i := range cells {
			cells[i].draw(face, ox+f.content.W-1, oy+i)
		}
	}
}

// trayPartAt returns the tray element under screen cell (x, y).
func (m *Model) trayPartAt(f trayFit, x, y int) trayHot {
	b := f.frame
	if !m.tray.on || !b.contains(x, y) {
		return trayHot{}
	}
	fx, fy := x-b.X, y-b.Y
	local := Box{W: b.W, H: b.H}
	switch {
	case fy == 0 && closeShows(b.W, true) && fx >= closeX(local) && fx < closeX(local)+closeW:
		return trayHot{part: trayClose}
	case fy == b.H-1:
		for _, btn := range m.trayButtons(b.W) {
			if fx >= btn.x0 && fx < btn.x1 {
				return trayHot{part: trayButton, id: btn.id}
			}
		}
	case onTrayRail(f, x, y):
		return trayHot{part: trayRail}
	case f.content.contains(x, y) && len(m.notes) > 0 && x-f.content.X < f.itemW:
		if rows, at := m.trayRows(f.lead, f.textW), m.tray.top+y-f.content.Y; at < len(rows) && rows[at].note != nil {
			return trayHot{part: trayItem, note: rows[at].note}
		}
	}
	return trayHot{part: trayFrame}
}

// hoverTray updates tray and scrollbar hover state at (x, y), returning true if visuals changed.
func (m *Model) hoverTray(x, y int) bool {
	hot := trayHot{}
	railed := false
	if m.tray.on {
		f := m.trayFit()
		hot = m.trayPartAt(f, x, y)
		railed = m.tray.grip.Hover(m.trayScrollbar(f), y-f.content.Y, hot.part == trayRail)
	}
	if hot == m.tray.hot && !railed {
		return false
	}
	m.tray.hot = hot
	m.owed = true
	return true
}

// dropHover clears window and bar hover highlights when the pointer enters a toast or tray.
func (m *Model) dropHover() bool {
	lit := m.hover != nil || m.hot != (barSpot{}) || m.hintHot != "" || m.hoverGrip
	m.hover, m.hoverEdge, m.hot, m.hoverGrip, m.hintHot = nil, rNone, barSpot{}, false, ""
	return lit
}

// dragging reports whether a window drag, resize, grab, or text selection is active.
func (m *Model) dragging() bool {
	return m.grab != nil || m.resizer != nil || m.held != nil || m.sel != nil
}

// notifyMouse routes mouse events to the open tray and visible toasts above other layers.
func (m *Model) notifyMouse(msg tea.MouseMsg) (tea.Cmd, bool) {
	mo := msg.Mouse()
	if m.tray.on {
		if cmd, done := m.trayMouse(msg, mo.X, mo.Y); done {
			return cmd, true
		}
	}
	if m.docked() != nil {
		return nil, false
	}
	t := m.toastAt(mo.X, mo.Y)
	if t == nil {
		return nil, false
	}
	switch msg := msg.(type) {
	case tea.MouseClickMsg:
		if t.gone {
			return nil, true
		}
		m.dismissToast(t, toastClicked)
		return m.wake(), true
	case tea.MouseWheelMsg:
		m.unmoved = true
		return nil, true
	case tea.MouseMotionMsg:
		if m.dragging() || msg.Button != tea.MouseNone {
			return nil, false
		}
		m.unmoved = !m.dropHover()
		return nil, true
	case tea.MouseReleaseMsg:
		if m.dragging() {
			return nil, false
		}
		m.unmoved = true
		return nil, true
	}
	return nil, false
}

// trayMouse handles mouse input inside the open tray (clicks outside dismiss it; active drags pass through).
func (m *Model) trayMouse(msg tea.MouseMsg, x, y int) (tea.Cmd, bool) {
	tr := &m.tray
	f := m.trayFit()
	if tr.grip.Holding() {
		switch msg := msg.(type) {
		case tea.MouseMotionMsg:
			if top, held := tr.grip.Drag(m.trayScrollbar(f), y-f.content.Y, msg.Button == tea.MouseLeft); held {
				return m.scrollTray(f, top-tr.top), true
			}
			// Treat a missed release on motion without the mouse button pressed as a release.
			m.owed = true
			m.hoverTray(x, y)
		case tea.MouseReleaseMsg:
			tr.grip.Release()
			m.hoverTray(x, y)
			m.owed = true
			return m.wake(), true
		}
	}
	// Consume motion, wheel, and release only within the tray frame; clicks outside dismiss.
	on := f.frame.contains(x, y)
	switch msg := msg.(type) {
	case tea.MouseClickMsg:
		if !on {
			return m.closeTray(), true
		}
		if msg.Button != tea.MouseLeft {
			return nil, true
		}
		return m.trayClick(f, x, y), true
	case tea.MouseWheelMsg:
		if !on {
			return nil, false
		}
		step := wheelStep(&tr.turns, msg, m.now())
		cmd := m.scrollTray(f, step)
		if m.hoverTray(x, y) {
			m.unmoved = false
		}
		return cmd, true
	case tea.MouseMotionMsg:
		if !on || m.dragging() {
			return nil, false
		}
		m.unmoved = !m.dropHover()
		return nil, true
	case tea.MouseReleaseMsg:
		if !on || m.dragging() {
			return nil, false
		}
		m.unmoved = true
		return nil, true
	}
	return nil, on
}

// trayClick handles left clicks on the tray close button, bottom buttons, items, or scrollbar.
func (m *Model) trayClick(f trayFit, x, y int) tea.Cmd {
	switch hot := m.trayPartAt(f, x, y); hot.part {
	case trayClose:
		return m.closeTray()
	case trayButton:
		return m.Fire(hot.id)
	case trayItem:
		m.removeNote(hot.note)
		m.hoverTray(x, y)
		return m.wake()
	case trayRail:
		switch hit, top := m.tray.grip.Press(m.trayScrollbar(f), y-f.content.Y); hit {
		case render.ScrollPageUp:
			return m.scrollTray(f, -max(f.rows-1, 1))
		case render.ScrollPageDown:
			return m.scrollTray(f, max(f.rows-1, 1))
		case render.ScrollJump:
			// Request a redraw so the dragged thumb stays highlighted.
			m.owed = true
			return tea.Batch(m.scrollTray(f, top-m.tray.top), m.wake())
		}
	}
	return nil
}

// scrollTray scrolls the tray by d rows, returning nil if clamped.
func (m *Model) scrollTray(f trayFit, d int) tea.Cmd {
	top := min(max(m.tray.top+d, 0), max(f.total-f.rows, 0))
	if top == m.tray.top {
		m.unmoved = true
		return nil
	}
	m.tray.top = top
	m.owed = true
	return m.wake()
}

// trayKey handles tray close, button digit shortcuts, and list navigation keys.
func (m *Model) trayKey(msg tea.KeyPressMsg) (tea.Cmd, bool) {
	if slices.Contains(m.keys.Lookup([]string{keys.Palette}, msg), "palette.close") {
		return m.closeTray(), true
	}
	f := m.trayFit()
	if !f.chip && !f.frame.empty() {
		for _, b := range m.trayButtons(f.frame.W) {
			if b.chord != "" && msg.Text == b.chord && msg.Mod == 0 {
				return m.Fire(b.id), true
			}
		}
	}
	if msg.Text != "" {
		return nil, false
	}
	page := max(f.rows-1, 1)
	for _, id := range m.keys.Lookup([]string{keys.List}, msg) {
		step := 0
		switch id {
		case "list.up":
			step = -1
		case "list.down":
			step = 1
		case "list.page.up":
			step = -page
		case "list.page.down":
			step = page
		case "list.top":
			step = -f.total
		case "list.bottom":
			step = f.total
		default:
			continue
		}
		return m.scrollTray(f, step), true
	}
	return nil, false
}

// trayAdded shifts scroll offset down to keep the viewport stable when a new note arrives while scrolled.
func (m *Model) trayAdded(n *note) {
	if m.tray.top == 0 || len(m.notes) < 2 {
		return
	}
	m.tray.top += len(m.noteLines(n, m.noteWidth(trayExtra))) + 1 + space.Gap
}

// ToggleTray opens or closes the notification tray.
func (m *Model) ToggleTray() tea.Cmd {
	if m.tray.on {
		return m.closeTray()
	}
	return m.openTray()
}

// openTray opens the tray at the top, dismissing active toasts and marking all notes seen.
func (m *Model) openTray() tea.Cmd {
	tr := &m.tray
	tr.on, tr.top = true, 0
	tr.grip.Drop()
	for _, t := range m.liveToasts() {
		m.dismissToast(t, toastTaken)
	}
	m.seeAll()
	tr.fade.Set(1)
	if m.motion == 0 {
		tr.fade.Snap()
	}
	if x, y, _, ok := m.Pointer(); ok {
		m.hoverTray(x, y)
	}
	m.owed = true
	return tea.Batch(m.wake(), m.trayTick())
}

// closeTray closes the tray and starts its fade-out.
func (m *Model) closeTray() tea.Cmd {
	tr := &m.tray
	if !tr.on {
		return nil
	}
	tr.on, tr.hot = false, trayHot{}
	tr.grip.Drop()
	tr.fade.Set(0)
	if m.motion == 0 {
		tr.fade.Snap()
	}
	m.owed = true
	return m.wake()
}

// stepTray advances the tray fade animation and reports whether it is still moving.
func (m *Model) stepTray(dt float64) bool {
	f := &m.tray.fade
	f.Set(flag(m.tray.on))
	if m.motion == 0 {
		f.Snap()
		return false
	}
	return f.StepLevels(dt/m.motion, fadeSteps)
}

// trayTickMsg refreshes relative timestamps in the open tray.
type trayTickMsg struct{ n int }

// trayTick schedules the next timestamp refresh tick while the tray is open.
func (m *Model) trayTick() tea.Cmd {
	if !m.tray.on {
		return nil
	}
	// strs.Relative reads the wall clock directly.
	now := time.Now()
	var next time.Duration
	for _, n := range m.notes {
		age := max(now.Sub(n.at), 0)
		if age >= 24*time.Hour {
			continue
		}
		d := min(time.Minute-age%time.Minute, 24*time.Hour-age)
		if next == 0 || d < next {
			next = d
		}
	}
	if next <= 0 {
		return nil
	}
	m.tray.ticks++
	n := m.tray.ticks
	return tea.Tick(next+time.Millisecond, func(time.Time) tea.Msg { return trayTickMsg{n: n} })
}
