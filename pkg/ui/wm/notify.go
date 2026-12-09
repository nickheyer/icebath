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

// noteState is how far the user has seen a notification.
type noteState uint8

const (
	// noteShowing is a notification with its toast on screen, which the user may still see in full.
	noteShowing noteState = iota
	// noteUnseen is a possibly missed notification, which the bell counts.
	noteUnseen
	// noteSeen is a notification the user has seen.
	noteSeen
)

// maxNotes is the log's notification limit. The oldest notifications go first.
const maxNotes = 200

// note is one notification in the log: its text, its level, its arrival time and its seen state. drawn caches its tray rows.
type note struct {
	text  string
	level Level
	at    time.Time
	state noteState
	drawn noteLook
}

// record adds a notification to the log and drops the oldest notifications past maxNotes.
func (m *Model) record(n *note) {
	m.notes = append(m.notes, n)
	if over := len(m.notes) - maxNotes; over > 0 {
		m.notes = slices.Delete(m.notes, 0, over)
	}
	m.notesRev++
}

// removeNote takes one notification out of the log.
func (m *Model) removeNote(n *note) {
	if i := slices.Index(m.notes, n); i >= 0 {
		m.notes = slices.Delete(m.notes, i, i+1)
		m.notesRev++
		m.owed = true
	}
}

// seeAll marks every notification in the log seen.
func (m *Model) seeAll() {
	for _, n := range m.notes {
		n.state = noteSeen
	}
	m.owed = true
}

// unseen returns the unseen notification count and the most severe level among those notifications.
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

// Unseen returns the count of notifications the user may have missed, which the bell shows.
func (m *Model) Unseen() int {
	count, _ := m.unseen()
	return count
}

// Silenced reports whether notifications only enter the log, without a toast.
func (m *Model) Silenced() bool { return m.silenced }

// ToggleSilence turns toasts off or on. While they are off, notifications still enter the log and the bell counts them. The choice is
// saved between runs with the layout.
func (m *Model) ToggleSilence() tea.Cmd {
	m.silenced = !m.silenced
	m.reshaped = true
	m.owed = true
	return nil
}

// silenceTitle returns the palette's title for the silence command, which says what it does now.
func (m *Model) silenceTitle() string {
	if m.silenced {
		return lang.Copy("command", "notify.silence", "undo", "Unsilence notifications")
	}
	return lang.Copy("command", "notify.silence", "title", "Silence notifications")
}

// ClearNotifications removes every notification and the toasts showing them, and closes the tray.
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

// bellMost is the bell's full count limit. A larger count shows as bellMost and a plus.
const bellMost = 99

// bellCount returns the count the bell shows after its mark: the unseen notifications up to bellMost, then 99+, and empty while none is
// unseen.
func bellCount(n int) string {
	switch {
	case n <= 0:
		return ""
	case n > bellMost:
		return strconv.Itoa(bellMost) + "+"
	}
	return strconv.Itoa(n)
}

// bellGlyph returns the bell's mark, or the muted mark while toasts are silenced.
func (m *Model) bellGlyph() string {
	if m.silenced {
		return m.theme.Glyphs.Muted
	}
	return m.theme.Glyphs.Bell
}

// bellWidth returns the columns the bell's box takes with its widest mark and its widest count, so the dials before it stay where they are
// while the count comes and goes.
func (m *Model) bellWidth() int {
	g := m.theme.Glyphs
	return 1 + max(ansi.StringWidth(g.Bell), ansi.StringWidth(g.Muted)) + 1 + len(bellCount(bellMost+1)) + 1
}

// bellActualWidth returns the columns the bell's box takes right now (without reserving room for unseen counts when unseen == 0).
func (m *Model) bellActualWidth() int {
	w := 1 + ansi.StringWidth(m.bellGlyph()) + 1
	if count, _ := m.unseen(); count > 0 {
		w += 1 + len(bellCount(count))
	}
	return w
}

// bellSlot returns the columns the bar keeps for the bell at its right end, and none when the fit removed the bell.
func (m *Model) bellSlot() int {
	if m.cut().bell {
		return 0
	}
	return m.bellActualWidth()
}

// bellSlotX returns the bell slot's first column. The slot ends edgeX columns from the screen's right side.
func (m *Model) bellSlotX() int { return m.width - m.edgeX() - m.bellSlot() }

// bellBox returns the bell's first column and its width on the bar: a box with a blank at each end around the mark, and the count after a
// blank while there is one, ending edgeX columns from the screen's right side. Its width is zero on a screen too narrow for it and when the
// bar's fit removed it. Painting and the mouse both use it.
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

// paintBell draws the bell. Its mark is dim while every notification is seen, and otherwise bright, with the count after it in the most
// severe unseen level's color. It is raised under the pointer like a dial, and tinted like the active chip while the tray is open. An open
// field hides it.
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

// trayItemExtra is the columns a tray item takes beside its mark lead and its text: a blank at each end of the item, so the text keeps off
// the edges of the lit item, and a blank before its close mark with the mark. trayExtra adds the scrollbar's rail.
const (
	trayItemExtra = 4
	trayExtra     = trayItemExtra + space.Rail
)

// trayPart is the part of the tray under the pointer.
type trayPart int

const (
	trayNone trayPart = iota
	// trayFrame is the tray's border, its inset, or a content row without a notification.
	trayFrame
	trayClose
	trayItem
	trayButton
	trayRail
)

// trayHot is the tray part under the pointer, with an item's notification and a button's action.
type trayHot struct {
	part trayPart
	note *note
	id   string
}

// trayState is the notification tray. on is true while it is open, fade is its shown share while it fades, top is its first visible content
// row, grip is its scrollbar's pointer state, and hot is the part under the pointer. ticks counts the tray ticks asked for, and only the
// last tick counts. frame caches its title and its ring, laid caches its rows, and empty, buttons and rail cache its empty line, its
// buttons and its scrollbar.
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

// trayFit is the tray's place this frame, in screen cells: its frame and content box, its mark lead, its text width, its item width with
// the close mark, the total content rows, the visible rows, and whether the frame shows only the bell's chip.
type trayFit struct {
	frame, content     Box
	lead, textW, itemW int
	total, rows        int
	chip               bool
}

// trayFit returns the tray's place. Its frame has the standard border and the full inset and fits an item and the scrollbar rail. It sits
// under the bell with its right side edgeX columns from the screen's right side and its top on the stage's top row, and grows with its
// content up to the stage's height. A screen too small for that frame with one content row gets the bell's chip frame instead, a
// frame with no text, and a screen too small even for that has no tray. trayFit also keeps the first visible row within the scrolling rows.
// Painting, the mouse and the keys all use it.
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

// trayScrollbar returns the scrollbar beside the tray's rows, lit where the pointer is on it.
func (m *Model) trayScrollbar(f trayFit) render.Scrollbar {
	return m.tray.grip.On(render.Scrollbar{Height: f.rows, Total: f.total, Offset: m.tray.top, Visible: f.rows})
}

// onTrayRail reports whether a screen cell lies on the open tray's scrollbar rail, its blank column and the bar, while the rows run past
// the content.
func onTrayRail(f trayFit, x, y int) bool {
	return f.content.contains(x, y) && f.total > f.rows && x >= f.content.X+f.content.W-space.Rail
}

// trayRow is one tray content row: a notification's text line, its arrival time, or the gap between two notifications.
type trayRow struct {
	// note is the notification on the row. It is nil when the row is a gap.
	note *note
	// line is the text line on the row, or -1 for the arrival time.
	line int
}

// trayLaidKey is the tray layout key: the log's change count, the mark lead and the text width.
type trayLaidKey struct {
	rev         uint64
	lead, textW int
}

// trayLaid is the tray's last row layout and its key.
type trayLaid struct {
	ok   bool
	key  trayLaidKey
	rows []trayRow
}

// trayRows returns the tray's content rows: the notifications newest first, each with its wrapped text and then its arrival time, and two
// notifications space.Gap rows apart. The rows are laid out again only after the log or the width changed.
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

// noteLook caches a notification's tray drawing: its text wrapped to textW columns, its plain and lit text rows, and its plain and lit
// arrival time rows.
type noteLook struct {
	textW int
	lines []string
	rows  [2][]strip[noteKey]
	time  [2]strip[noteKey]
}

// noteKey is a notification row's drawing key besides its text: the theme, the mark lead, the item width and the arrival time words.
type noteKey struct {
	look        uint64
	lead, width int
	label       string
}

// noteLines returns the notification's text wrapped to textW columns, and wraps it again only after the width changed.
func (m *Model) noteLines(n *note, textW int) []string {
	d := &n.drawn
	if d.lines == nil || d.textW != textW {
		d.textW, d.lines = textW, wrapNote(n.text, textW)
		d.rows = [2][]strip[noteKey]{}
	}
	return d.lines
}

// litBg returns the hovered tray item's background, the palette's selected row color.
func (m *Model) litBg() color.Color {
	t := m.theme
	if t.Plain {
		return t.Steel
	}
	return theme.Mix(t.Surface, t.Ice, 0.1)
}

// noteRow returns the drawing for a notification's tray row, plain or lit. Every row is as wide as the item and starts with a blank, so the
// text keeps off the lit item's edge. A text row has the mark in its own column after that blank and a text line in the full text color,
// and the time row has the kit's relative arrival time under the text.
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

// trayEmptyKey is the empty tray line's drawing key: the theme, the language and the wrap width.
type trayEmptyKey struct {
	look, lang uint64
	width      int
}

// trayEmpty returns the empty tray line's rows, wrapped to width columns. They are drawn again only after their key changed.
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

// railCells caches a scrollbar's cells that the manager paints itself, one per row, with the scrollbar and the theme they show.
type railCells struct {
	ok    bool
	at    render.Scrollbar
	look  uint64
	cells []strip[uint64]
}

// of returns the scrollbar's cells, drawn again only after the scrollbar, its lit part or the theme changed. A cell without a background
// gets the surface color.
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

// trayRailCells returns the tray scrollbar's cells.
func (m *Model) trayRailCells(f trayFit) []strip[uint64] {
	return m.tray.rail.of(m, m.trayScrollbar(f))
}

// edgeButton is a button on the tray's bottom edge: its action, its word, the key that presses it, and the columns it covers counted from
// the frame's left edge.
type edgeButton struct {
	id, label, chord string
	x0, x1           int
}

// trayTyped reports whether a number typed while the tray is open goes into the text of the window under it, so the tray's buttons
// ignore numbers then.
func (m *Model) trayTyped() bool {
	under := m.overlay
	if under == nil {
		under = m.focused()
	}
	return under != nil && TakesText(under.card)
}

// trayButtons returns the buttons on the bottom edge of a tray w columns wide: Clear while there is a notification, then Silence or
// Unsilence, each with the number that presses it after its word, 1 for the first. The numbers are left out while the window under the
// tray takes text, because a number types there. The row has a blank cell at each end and fits the edge between its corners and line
// cells. On an edge too narrow for them the last button goes first. Painting, the keys and the mouse all use it.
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

// trayButtonsKey lists what the tray's buttons are drawn from: the theme and the language their words come from, the tray's width,
// whether toasts are silenced, whether the log has a notification, whether the buttons show their numbers, and the button under the
// pointer.
type trayButtonsKey struct {
	look, lang           uint64
	w                    int
	silenced, any, keyed bool
	hot                  string
}

// paintTrayButtons draws the tray's buttons into its bottom edge, the one under the pointer lit as a window's button is.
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

// paintTray draws the open tray, and the closing tray while it fades out: a frame with the standard chrome, a still lit ring, its title,
// its close mark and its buttons on its bottom edge, and the notifications newest first in its content, beside the scrollbar while they
// run past its rows. A screen too small for that frame shows the bell's chip in a frame instead. It floats over the toasts and does not
// dim anything under it.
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

// paintTrayRows draws the visible tray rows into its content: each notification's mark, text and arrival time, the hovered item lit with
// its close mark on its first visible row and a blank after the mark, and the scrollbar in the rail while the rows run past the content.
// An empty tray shows its empty line only, under the text column.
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

// trayPartAt returns the open tray's part over the screen cell, and no part off the tray.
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

// hoverTray finds the open tray's part under the pointer, and reports whether that part changed, which lights or darkens it. On the
// scrollbar it reports whether the bar's lit part changed: a cap, the track or the thumb.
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

// dropHover takes the pointer's light off the windows and the bar for a pointer over a toast or the tray, and reports whether anything was
// lit.
func (m *Model) dropHover() bool {
	lit := m.hover != nil || m.hot != (barSpot{}) || m.hintHot != "" || m.hoverGrip
	m.hover, m.hoverEdge, m.hot, m.hoverGrip, m.hintHot = nil, rNone, barSpot{}, false, ""
	return lit
}

// dragging reports whether a window drag is in progress: a carried window, a resize, a held control or a text sweep.
func (m *Model) dragging() bool {
	return m.grab != nil || m.resizer != nil || m.held != nil || m.sel != nil
}

// notifyMouse routes the mouse to the notification layers over everything else, the open tray and then the toasts, and reports false when
// the event passes to the bar, the overlay or the windows. A click on a toast dismisses it, and the click, the wheel and the pointer's
// light stop at the toast. A drag in progress passes under a toast.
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

// trayMouse routes the mouse while the tray is open, and reports false for events that pass to the toasts, the bar and the windows:
// pointer motion, a wheel turn or a release off the tray's frame, and the motion and the release of a window drag. A scrollbar thumb drag
// follows the pointer anywhere. A click outside the tray's frame closes the tray and stops there, including a click on the bell.
func (m *Model) trayMouse(msg tea.MouseMsg, x, y int) (tea.Cmd, bool) {
	tr := &m.tray
	f := m.trayFit()
	if tr.grip.Holding() {
		switch msg := msg.(type) {
		case tea.MouseMotionMsg:
			if top, held := tr.grip.Drag(m.trayScrollbar(f), y-f.content.Y, msg.Button == tea.MouseLeft); held {
				return m.scrollTray(f, top-tr.top), true
			}
			// A move with no button down missed the release, so the thumb was released and puts out its light
			m.owed = true
			m.hoverTray(x, y)
		case tea.MouseReleaseMsg:
			tr.grip.Release()
			m.hoverTray(x, y)
			m.owed = true
			return m.wake(), true
		}
	}
	// The pointer, the wheel and a release stop at the tray only over its frame, and a click anywhere off the frame closes the tray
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

// trayClick carries out a left click on the open tray: the close mark closes it, a button fires its action, a click on a notification
// removes it from the log, and the scrollbar pages or grabs its thumb.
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
			// The held thumb lights even where the press left the rows where they were
			m.owed = true
			return tea.Batch(m.scrollTray(f, top-m.tray.top), m.wake())
		}
	}
	return nil
}

// scrollTray scrolls the tray's rows by d within the scrolling rows, and leaves the screen unchanged when the rows stay.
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

// trayKey handles the keys the open tray answers: the palette's close key closes it, a button's number presses it, and the list keys
// without text scroll it. Every other key reaches the window, so typing continues while the tray is open.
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

// trayAdded keeps the visible rows still when a notification arrives at the top of a scrolled tray. A tray at its first row shows the new
// notification at the top, over the others.
func (m *Model) trayAdded(n *note) {
	if m.tray.top == 0 || len(m.notes) < 2 {
		return
	}
	m.tray.top += len(m.noteLines(n, m.noteWidth(trayExtra))) + 1 + space.Gap
}

// ToggleTray opens the notification tray, or closes it while it is open.
func (m *Model) ToggleTray() tea.Cmd {
	if m.tray.on {
		return m.closeTray()
	}
	return m.openTray()
}

// openTray opens the tray at its first row. The tray shows every notification, so all of them count as seen, and the toasts leave.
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

// closeTray closes the tray, which fades out and no longer takes the mouse or the keys.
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

// stepTray fades the tray in or out in the standard fade steps, and reports whether it is still moving.
func (m *Model) stepTray(dt float64) bool {
	f := &m.tray.fade
	f.Set(flag(m.tray.on))
	if m.motion == 0 {
		f.Snap()
		return false
	}
	return f.StepLevels(dt/m.motion, fadeSteps)
}

// trayTickMsg asks the open tray to draw its arrival times again. n is the tick's number, and only the last tick counts.
type trayTickMsg struct{ n int }

// trayTick asks for a tick at the next change to an arrival time's words in the open tray. It returns nil while the tray is closed or when
// every time is a date, which does not change.
func (m *Model) trayTick() tea.Cmd {
	if !m.tray.on {
		return nil
	}
	// The kit's relative words read the wall clock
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
