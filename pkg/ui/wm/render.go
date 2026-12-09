package wm

import (
	"cmp"
	"image/color"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wheel"
)

const (
	// minContentW and minContentH are the minimum content size of a frame. A frame with room for its border, its full inset and that much
	// content shows its content inside the inset. A smaller frame shows only its glyph chip.
	minContentW = 4
	minContentH = 3
	// mainContentW and stackContentW are the minimum content widths for the main area and the stack side by side.
	mainContentW  = 20
	stackContentW = 14
	// minLabelW is the minimum width the empty stage gives a label beside its key.
	minLabelW = 8
	// minTitleW is the narrowest title piece that the top edge of a frame showing content keeps room for.
	minTitleW = 8
	// frameTitleW is the narrowest top edge with room for a title piece of minTitleW columns: the corner and a line cell at each end, and
	// the piece. No frame that shows content is narrower.
	frameTitleW = 2*edgeLead + minTitleW
)

// Each piece painted on a frame's edge, such as the title, the close mark and the buttons, has one blank cell at each end. edgeLead is
// the number of cells an edge keeps before its first piece and after its last piece: the corner and one line cell. edgeGap is the least
// number of line cells between two pieces. A piece shows whole with its blanks or not at all.
const (
	edgeLead = 2
	edgeGap  = 1
)

// minContent returns the entry's minimum content size: minContentW by minContentH, or the content a dialog, a floating window or the
// palette's sheet was sized for where that is smaller.
func minContent(e *entry) (w, h int) {
	w, h = minContentW, minContentH
	if e != nil && e.fit.W > 0 {
		w = min(w, e.fit.W)
	}
	if e != nil && e.fit.H > 0 {
		h = min(h, e.fit.H)
	}
	return w, h
}

// roomy reports whether a frame w by h shows content: it holds its border, the full inset on both axes and at least minW by minH of
// content, and its top edge has room for a title piece of minTitleW columns.
func (m *Model) roomy(w, h, minW, minH int) bool {
	return w >= frameTitleW && w-2-2*m.insetX() >= max(minW, 1) && h-2-2*space.InsetY >= max(minH, 1)
}

// shows reports whether the entry's frame f shows its content. A frame has two states: it has its full inset on both axes, its content
// inside it and room for a title piece on its top edge, or it is too small for that and shows only its glyph chip, with no text at all.
func (m *Model) shows(e *entry, f Box) bool {
	w, h := minContent(e)
	return m.roomy(f.W, f.H, w, h)
}

// contentRect returns the box inside a frame's border and its full inset, in the coordinates f is given in. Painting, the cursor and every
// hit test convert through it, and only for a frame that shows its content.
func (m *Model) contentRect(f Box) Box {
	px, py := m.insetX(), space.InsetY
	return Box{f.X + 1 + px, f.Y + 1 + py, f.W - 2 - 2*px, f.H - 2 - 2*py}
}

// paintChip writes a glyph, a frame's chip, in the middle of a frame w by h that is too small for its content. Inside a ring the chip keeps
// the inset from the border on every side, and it is left out where the inside lacks room for that. A frame too small for a ring has no
// line, so its chip may take any of its cells. An odd leftover column goes to the right and an odd leftover row goes below.
func (m *Model) paintChip(face screen, glyph string, w, h int, lit float64) {
	x, y, cw, ch := 0, 0, w, h
	if w >= 3 && h >= 3 {
		px, py := m.insetX(), space.InsetY
		x, y, cw, ch = 1+px, 1+py, w-2-2*px, h-2-2*py
	}
	gw := ansi.StringWidth(glyph)
	if gw == 0 || cw < gw || ch < 1 {
		return
	}
	fg := theme.Mix(m.theme.TextDim, m.theme.Accent, math.Max(lit, 0.35))
	m.put(face, x+(cw-gw)/2, y+(ch-1)/2, glyph, uv.Style{Fg: fg, Bg: m.theme.Surface})
}

// View composites the bar, the stage, the veil, the overlay, the toasts, the notification tray and the leader sheet into a full screen view
// with mouse tracking.
// It returns the screen as last drawn while the messages since then changed nothing on screen.
func (m *Model) View() tea.View {
	if !m.owed && m.viewed {
		return m.view
	}
	m.owed, m.veiled, m.keepers = false, 0, m.keepers[:0]
	m.composed++
	buf := m.frame()
	buf.Fill(&uv.Cell{Content: " ", Width: 1, Style: uv.Style{Bg: m.theme.Bg}})
	m.paintBar(buf)
	if m.leaving != nil {
		m.paintWorkspace(m.leaving, int(math.Round(m.leaving.shift.Pos)), false)
	}
	if ws := m.Active(); ws != nil {
		m.paintWorkspace(ws, int(math.Round(ws.shift.Pos)), true)
	}
	// The overlay is placed before the sweep is painted, because the sweep stays out of the overlay's frame
	if m.overlay != nil {
		m.placeOverlay()
	}
	// The sweep lights the text of its window under whatever lies over that window: the veil, a dialog, the toasts and the leader sheet
	m.paintSelection(buf)
	if veil := stepped(m.veil.Pos, fadeSteps); veil > 0 {
		m.paintBackdrop(veil)
		m.veiled = veil
	}
	if m.parting != nil {
		m.paintBody(m.parting, false, 0)
	}
	if m.overlay != nil {
		m.paintBody(m.overlay, true, 0)
	}
	if m.docked() == nil {
		m.paintToasts()
	}
	m.paintTray()
	m.paintLeader()
	// A window in a right to left language shows the frame laid out from the right edge
	if m.mirrored() {
		m.layRightToLeft(buf)
	}
	var content string
	if !m.direct {
		content = m.text(buf)
	}
	v := tea.NewView(content)
	v.AltScreen = true
	v.MouseMode = m.mouse
	v.BackgroundColor = m.theme.Bg
	v.WindowTitle = m.title
	// The cursor stays hidden while the keys after the leader wait, because no key reaches the card with the cursor
	if !m.leader.on {
		v.Cursor = m.cursor()
	}
	if v.Cursor != nil && m.mirrored() {
		v.Cursor.X = m.screenColumn(v.Cursor.X, v.Cursor.Y)
	}
	v.ReportFocus = true
	_, activeCard := m.front()
	v.KeyboardEnhancements.ReportEventTypes = raw(activeCard)
	v.ProgramStatus = m.status
	m.view, m.viewed = v, true
	return v
}

// Composed returns the cells from the last composed frame, in screen layout, and the number of frames composed so far. That number grows
// each time the cells may have changed. The kit reads these cells to find, by position, the pictures that the terminal places.
func (m *Model) Composed() ([]uv.Line, uint64) {
	if m.buf.Buffer == nil {
		return nil, m.composed
	}
	return m.buf.Lines, m.composed
}

// fadeSteps is the number of shades that every fade uses: the veil, a card that appears or leaves, the focus and pointer light on a ring,
// and the urgency glow. Each shade is one eighth of the way, finer than a terminal can distinguish over the quarter second that a fade
// lasts. So a fade over the full screen draws it a handful of times instead of on every frame, and the fade tail draws nothing at all.
const fadeSteps = 8.0

// stepped rounds the share v to the nearest whole step when a unit is split into the given number of steps.
func stepped(v, steps float64) float64 { return math.Round(v*steps) / steps }

// printed caches the screen rows from the last text conversion: the cells in each row with the row text, so a row with unchanged cells
// keeps its text, and the full screen text, which stays while no row changes, so a frame that changed nothing gives the terminal the same
// text again.
type printed struct {
	cells   []uv.Line
	text    []string
	ok      []bool
	content string
	whole   bool
}

// text returns the composed screen as text, identical to rendering every row. It renders a row again only when a cell in that row changed.
func (m *Model) text(buf screen) string {
	s := &m.printed
	h := len(buf.Lines)
	if len(s.cells) != h {
		s.cells, s.text, s.ok, s.whole = make([]uv.Line, h), make([]string, h), make([]bool, h), false
	}
	changed := !s.whole
	size := 0
	for y, line := range buf.Lines {
		if !s.ok[y] || !slices.Equal(line, s.cells[y]) {
			s.text[y] = line.Render()
			s.cells[y] = append(s.cells[y][:0], line...)
			s.ok[y], changed = true, true
		}
		size += len(s.text[y]) + 1
	}
	if changed {
		var b strings.Builder
		b.Grow(size)
		for y, text := range s.text {
			if y > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(text)
		}
		s.content, s.whole = b.String(), true
	}
	return s.content
}

// strip is one row of cells drawn from a styled string. It stays while its key stays the same, so unchanged chrome is not styled or read
// back into cells again.
type strip[K comparable] struct {
	key   K
	ok    bool
	width int
	cells []uv.Cell
}

// of returns the strip for the text that build makes for key, as wide as that text. It calls build again only when key differs from the
// strip key.
func (s *strip[K]) of(m *Model, key K, build func() string) *strip[K] {
	if !s.stale(key) {
		return s
	}
	text := build()
	s.set(m, key, text, ansi.StringWidth(text))
	return s
}

// stale reports whether the strip is unset or was made for a different key.
func (s *strip[K]) stale(key K) bool { return !s.ok || s.key != key }

// set draws the text into the strip for the key over width columns. Every caller passes the text's own width, so the strip holds the full
// text, and the drawing area only guards the strip's edge.
func (s *strip[K]) set(m *Model, key K, text string, width int) {
	s.key, s.ok, s.width = key, true, max(width, 0)
	if m.row.Buffer == nil || m.row.Width() < s.width {
		m.row = screen{uv.NewBuffer(max(s.width, 64), 1)}
	}
	drawText(m.row, text, uv.Rect(0, 0, s.width, 1))
	s.cells = append(s.cells[:0], m.row.Lines[0][:s.width]...)
}

// Lays the strip onto the buffer from column x of row y the way drawing its text there does: the columns it covers cleared, then its cells,
// preserving the existing background color on any blank non-continuation cells so overlays never punch holes.
func (s *strip[K]) draw(buf screen, x, y int) {
	var fillBg color.Color
	if c := buf.CellAt(x, y); c != nil {
		fillBg = c.Style.Bg
	}
	for i := 0; i < s.width; i++ {
		buf.SetCell(x+i, y, nil)
	}
	for i := range s.cells {
		if c := &s.cells[i]; !c.IsZero() {
			buf.SetCell(x+i, y, c)
		} else if fillBg != nil && (i == 0 || s.cells[i-1].Width <= 1) {
			buf.SetCell(x+i, y, &uv.Cell{Content: " ", Width: 1, Style: uv.Style{Bg: fillBg}})
		}
	}
}

// Writes a cell onto the stage blended over what is there by alpha, text beneath fading out under a blank
func (m *Model) ink(x, y int, c uv.Cell, alpha float64) {
	if x < 0 || y < barHeight || x >= m.width || y >= m.height {
		return
	}
	if alpha >= 1 || m.theme.Plain {
		m.buf.SetCell(x, y, &c)
		return
	}
	// A fading picture no longer marks an image with its colors. It shows as a blank cell in its background color, and the image that the
	// terminal placed over it disappears.
	if gfx.Pictured(&c) {
		c = uv.Cell{Content: " ", Width: 1, Style: uv.Style{Bg: c.Style.Bg}}
	}
	t := m.theme
	old := m.buf.CellAt(x, y)
	oldBg := color.Color(t.Bg)
	if old != nil {
		oldBg = cmp.Or(old.Style.Bg, t.Bg)
	}
	bg := theme.Mix(oldBg, cmp.Or(c.Style.Bg, t.Bg), alpha)
	if c.Content == " " || c.Content == "" {
		m.buf.SetCell(x, y, &uv.Cell{Content: " ", Width: 1, Style: uv.Style{Bg: bg}})
		return
	}
	c.Style.Bg, c.Style.Fg = bg, theme.Mix(bg, cmp.Or(c.Style.Fg, t.Text), alpha)
	m.buf.SetCell(x, y, &c)
}

// Scratch buffer at least w by h filled with the surface, where one card is composed before it is stamped
func (m *Model) face(w, h int) screen {
	if m.card.Buffer == nil || m.card.Width() < w || m.card.Height() < h {
		cw, ch := w, h
		if m.card.Buffer != nil {
			cw, ch = max(cw, m.card.Width()), max(ch, m.card.Height())
		}
		m.card = screen{uv.NewBuffer(cw, ch)}
	}
	m.card.FillArea(&uv.Cell{Content: " ", Width: 1, Style: uv.Style{Bg: m.theme.Surface}}, uv.Rect(0, 0, w, h))
	return m.card
}

// stamp lays the composed card face onto the stage at its frame and blends every cell once by its alpha. A picture drawn in cells takes
// the card fade one band of rows at a time, so the fade writes each picture cell once. A picture on the card shows as an empty surface
// cell until its band appears, and in its resting colors after that. A picture under the incoming card shows in full until the band over
// it appears. Then the picture disappears at once and the card fades in over the bare surface there.
func (m *Model) stamp(face screen, p placed) {
	if p.alpha >= 1 || m.theme.Plain {
		face.Draw(m.buf, uv.Rect(p.x, p.y, p.w, p.h))
		return
	}
	t := m.theme
	shown := int(math.Round((1 - p.fade) * fadeSteps))
	own := func(c *uv.Cell) bool { return c.Style.Bg != nil && c.Style.Bg != t.Surface }
	// ground is the empty cell background on a card below this card, darkened by any veil over it
	ground := color.Color(t.Surface)
	if m.veiled > 0 {
		ground = theme.Shade(t.Surface, backdropDim*m.veiled)
	}
	for y := 0; y < p.h; y++ {
		var picture, under []bool
		if p.fade > 0 && y < len(face.Lines) {
			picture = pictured(face.Lines[y][:min(p.w, len(face.Lines[y]))], own, &m.marks)
		}
		if sy := p.y + y; sy >= barHeight && sy < len(m.buf.Lines) {
			under = pictured(m.buf.Lines[sy], m.filled, &m.below)
		}
		for x := 0; x < p.w; {
			c := face.CellAt(x, y)
			var cell uv.Cell
			if c == nil || c.Width == 0 {
				// Empty cells on face must still ink the opaque surface background during fades so underlying text never bleeds through.
				cell = uv.Cell{Content: " ", Width: 1, Style: uv.Style{Bg: t.Surface}}
			} else {
				cell = *c
			}
			if sx := p.x + x; sx >= 0 && sx < len(under) && under[sx] {
				if shown < m.band(p.y+y) {
					x += cell.Width
					continue
				}
				m.buf.SetCell(sx, p.y+y, &uv.Cell{Content: " ", Width: 1, Style: uv.Style{Bg: ground}})
			}
			switch {
			case picture == nil || !picture[x]:
				m.ink(p.x+x, p.y+y, cell, p.alpha)
			case shown >= m.band(p.y+y):
				m.ink(p.x+x, p.y+y, cell, 1-p.veil)
			default:
				m.ink(p.x+x, p.y+y, uv.Cell{Content: " ", Width: 1, Style: uv.Style{Bg: t.Surface}}, p.alpha)
			}
			x += cell.Width
		}
	}
}

// filled reports whether a stage cell with no text has its own fill color, other than the card surface color or the stage background.
func (m *Model) filled(c *uv.Cell) bool {
	return c.Style.Bg != nil && c.Style.Bg != m.theme.Surface && c.Style.Bg != m.theme.Bg
}

// Least block elements in a row of cells, with nothing between them but cells filled with a color, that make a picture drawn in cells
const pictureLeast = 4

// block reports whether a cell has a block element with its own foreground color, like the cells in a picture drawn in cells.
func block(c *uv.Cell) bool {
	if c.Style.Fg == nil || c.Width != 1 {
		return false
	}
	r, size := utf8.DecodeRuneInString(c.Content)
	return size > 0 && size == len(c.Content) && r >= 0x2580 && r <= 0x259f
}

// pictured marks the cells in a row that belong to a picture drawn in cells, such as a banner or an image laid out in half blocks, and
// returns nil when the row has no picture. A picture spans from the first to the last block element in a run of colored block elements
// and filled cells, when the run has pictureLeast block elements or more. Every picture cell has its own colors, so a fade over a picture
// writes the full picture again at each step: the picture cell count times the few dozen bytes that set two colors. The fades take a
// picture one band of rows at a time instead, which writes each picture cell once. The filled function reports whether a cell is empty
// except for a background color. The answer lives in marks and stays valid until marks is passed to pictured again.
func pictured(line []uv.Cell, filled func(*uv.Cell) bool, marks *[]bool) []bool {
	found := false
	for i := 0; i < len(line); {
		if !block(&line[i]) {
			i++
			continue
		}
		last, blocks, j := i, 0, i
		for ; j < len(line); j++ {
			c := &line[j]
			if block(c) {
				last, blocks = j, blocks+1
			} else if c.Width != 1 || c.Content != " " && c.Content != "" || !filled(c) {
				break
			}
		}
		if blocks >= pictureLeast {
			if !found {
				*marks = append((*marks)[:0], make([]bool, len(line))...)
				found = true
			}
			for k := i; k <= last; k++ {
				(*marks)[k] = true
			}
		}
		i = j
	}
	if !found {
		return nil
	}
	return *marks
}

// bandOf returns the fade step, from 1 to fadeSteps, at which a row out of rows appears, lights up or comes out from under the veil. Rows
// arrive in bands from the last row up. A fade in the other direction removes the rows from the first row down.
func bandOf(row, rows int) int {
	if rows < 1 {
		return 1
	}
	return 1 + min(max(rows-1-row, 0), rows-1)*int(fadeSteps)/rows
}

// band returns the fade step at which a picture drawn in cells takes the fade in the given screen row. Every fade counts screen rows,
// regardless of the card under the picture or where that card is moving, so fades that run together, like the light on an appearing card
// and the dim on a card under the veil, change a picture cell in the same frame. A card that is still moving into place also takes the
// rows in the same order on every frame.
func (m *Model) band(row int) int { return bandOf(row, m.height) }

// paintWorkspace draws the tiles, the zoomed and carried tiles over them, then the floats, or the empty stage's block when there is no
// window. Dx is the workspace's slide: every window's frame has it already, and the empty block and a carried tile's ghost move by it.
func (m *Model) paintWorkspace(ws *Workspace, dx int, shown bool) {
	if dx <= -m.width || dx >= m.width {
		return
	}
	// The slide fades by the whole cells it has left, so a frame near its end that moves it by less than a cell draws nothing new
	veil := 0.0
	if m.width > 0 {
		veil = min(math.Abs(float64(dx))/float64(m.width), 1) * slideFade
	}
	if len(ws.tiles)+len(ws.floats) == 0 {
		m.paintEmpty(dx, veil)
		return
	}
	var held, top *entry
	for _, e := range ws.tiles {
		switch {
		case e.held:
			held = e
		case e == ws.zoom:
			top = e
		default:
			m.paintBody(e, shown, veil)
		}
	}
	if top != nil {
		m.paintBody(top, shown, veil)
	}
	if held != nil {
		m.paintGhost(held, dx)
		m.paintBody(held, shown, veil)
	}
	for _, e := range ws.floats {
		m.paintBody(e, shown, veil)
	}
}

// paintEmpty paints the block in the middle of a stage with no window: a dim line saying so, then space.Gap blank rows, then a row for
// every bound action the empty stage offers. Text too wide for the block wraps, a wrapped label hanging under the label column. The block
// keeps a frame's inset from the screen's sides and is centered on the stage, an odd leftover column going to the right and an odd leftover
// row going below. Offers the stage is too short for are left out whole from the last, and a stage too short for the line stays empty.
func (m *Model) paintEmpty(dx int, veil float64) {
	st := m.stage()
	room := st.W - 2*m.insetX()
	if room < 1 || st.H < 1 {
		return
	}
	c := &m.emptied
	key := emptyKey{look: m.look, keys: m.keys.Version(), lang: lang.Version(), veil: veil, room: room}
	if len(c.head) == 0 || c.head[0].stale(key) || !slices.Equal(c.ids, m.empty) {
		m.layEmpty(c, key)
		c.ids = append(c.ids[:0], m.empty...)
	}
	if len(c.head) > st.H {
		return
	}
	h, offers := len(c.head), 0
	for _, rows := range c.offers {
		gap := 0
		if offers == 0 {
			gap = space.Gap
		}
		if h+gap+len(rows) > st.H {
			break
		}
		h += gap + len(rows)
		offers++
	}
	x, y := st.X+(st.W-c.w)/2+dx, st.Y+(st.H-h)/2+barHeight
	for i := range c.head {
		c.head[i].draw(m.buf, x, y)
		y++
	}
	y += space.Gap
	for _, rows := range c.offers[:offers] {
		for i := range rows {
			rows[i].draw(m.buf, x, y)
			y++
		}
	}
}

// emptyKey lists what the empty stage's block is drawn from besides the actions it offers: the theme, the keys and the language its words
// come from, how far a slide fades it, and the columns it may take.
type emptyKey struct {
	look, keys, lang uint64
	veil             float64
	room             int
}

// laidEmpty is the empty stage's block as last laid out: the actions it offers, its widest row, the rows that say there is no window, and
// every offer's rows.
type laidEmpty struct {
	ids    []string
	w      int
	head   []strip[emptyKey]
	offers [][]strip[emptyKey]
}

// layEmpty lays the empty stage's block out for the key within key.room columns: the line saying there is no window, and a row for every
// bound action with its key and its label in two columns render.ColumnGap apart. Text too wide for its column wraps at its spaces, a word
// longer than the column breaking where the column ends, so no text is cut. The offers are left out when the room is too narrow for the key
// column, the gap and a label of minLabelW columns.
func (m *Model) layEmpty(c *laidEmpty, key emptyKey) {
	t := m.theme
	type offer struct {
		key   string
		lines []string
	}
	var offers []offer
	keyW := 0
	for _, id := range m.empty {
		a, ok := m.keys.Action(id)
		k := m.keys.Reach(id)
		if !ok || k == "" {
			continue
		}
		label := a.LabelText()
		if first, size := utf8.DecodeRuneInString(label); size > 0 {
			label = lang.Upper(string(first)) + label[size:]
		}
		offers = append(offers, offer{key: k, lines: []string{label}})
		keyW = max(keyW, ansi.StringWidth(k))
	}
	labelRoom := key.room - keyW - render.ColumnGap
	if labelRoom < minLabelW {
		offers = nil
	}
	labelW := 0
	for i := range offers {
		offers[i].lines = wrapNote(offers[i].lines[0], labelRoom)
		for _, line := range offers[i].lines {
			labelW = max(labelW, ansi.StringWidth(line))
		}
	}
	head := wrapNote(lang.T("No windows yet."), key.room)
	c.w = 0
	for _, line := range head {
		c.w = max(c.w, ansi.StringWidth(line))
	}
	if len(offers) > 0 {
		c.w = max(c.w, keyW+render.ColumnGap+labelW)
	}
	fade := func(fg color.Color) lipgloss.Style {
		return lipgloss.NewStyle().Background(t.Bg).Foreground(theme.Mix(fg, t.Bg, key.veil))
	}
	c.head = slices.Grow(c.head[:0], len(head))[:len(head)]
	for i, line := range head {
		text := fade(t.TextDim).Render(line)
		c.head[i].set(m, key, text, ansi.StringWidth(text))
	}
	c.offers = slices.Grow(c.offers[:0], len(offers))[:len(offers)]
	for i, o := range offers {
		rows := slices.Grow(c.offers[i][:0], len(o.lines))[:len(o.lines)]
		for j, line := range o.lines {
			lead := strings.Repeat(" ", keyW+render.ColumnGap)
			if j == 0 {
				lead = o.key + strings.Repeat(" ", keyW-ansi.StringWidth(o.key)+render.ColumnGap)
			}
			text := fade(t.Accent).Render(lead) + fade(t.Text).Render(line)
			rows[j].set(m, key, text, ansi.StringWidth(text))
		}
		c.offers[i] = rows
	}
}

// Faintly lit box with a ghost ring where a carried card will land
func (m *Model) paintGhost(e *entry, dx int) {
	b := e.box
	if b.W < 2 || b.H < 2 {
		return
	}
	t := m.theme
	f := Box{b.X + dx, b.Y + barHeight, b.W, b.H}
	bg := t.Bg
	if !t.Plain {
		bg = theme.Mix(t.Bg, t.Ice, 0.1)
		m.fillBox(f, uv.Cell{Content: " ", Width: 1, Style: uv.Style{Bg: bg}})
	}
	st := uv.Style{Fg: t.Ghost, Bg: bg}
	m.perimeter(f.X, f.Y, f.W, f.H, func(px, py int, ch string) {
		m.put(m.buf, px, py, ch, st)
	})
}

// fillBox writes c into every stage cell inside the box b.
func (m *Model) fillBox(b Box, c uv.Cell) {
	for y := max(b.Y, barHeight); y < min(b.Y+b.H, m.height); y++ {
		for x := max(b.X, 0); x < min(b.X+b.W, m.width); x++ {
			m.buf.SetCell(x, y, &c)
		}
	}
}

// placed is the card screen frame for this frame, with the ring light, the hover light and the opacity.
type placed struct {
	x, y, w, h int
	lit, hover float64
	alpha      float64
	// fade is the share of the card that its own fade removes while the card appears or leaves, and veil is the share that the workspace
	// slide removes. The alpha is one minus the larger share
	fade, veil float64
}

// place returns the card's screen frame for this frame, its frame on the stage moved under the bar, and false when no part of the card
// would show.
func (m *Model) place(e *entry, shown bool, veil float64) (placed, bool) {
	f := e.frame()
	x, y, w, h := f.X, f.Y+barHeight, f.W, f.H
	if w < 1 || h < 1 || x >= m.width || x+w <= 0 || y >= m.height {
		return placed{}, false
	}
	lit, hover := stepped(e.lit.Pos, fadeSteps), stepped(e.hover.Pos, fadeSteps)
	if !shown {
		lit = 0
	}
	fade := math.Max(1-stepped(e.open.Pos, fadeSteps), stepped(e.hide.Pos, fadeSteps))
	alpha := 1 - math.Max(fade, veil)
	if alpha <= 0.01 {
		return placed{}, false
	}
	if m.theme.Plain {
		alpha = 1
	}
	return placed{x: x, y: y, w: w, h: h, lit: lit, hover: hover, alpha: alpha, fade: fade, veil: veil}, true
}

// paintBody composes a card as a surface with its ring, its content and the pieces on its edges, or with only its glyph chip when the
// frame is too small for its content with the full inset.
func (m *Model) paintBody(e *entry, shown bool, veil float64) {
	p, ok := m.place(e, shown, veil)
	if !ok {
		return
	}
	w, h := p.w, p.h
	face := m.face(w, h)
	f := Box{0, 0, w, h}
	if !m.shows(e, f) {
		// No piece shows on the edges of a chip, so none answers a click either
		e.lineX0, e.lineX1, e.lineAction = 0, 0, ""
		e.hints, e.buttons = e.hints[:0], e.buttons[:0]
		if w >= 3 && h >= 3 {
			m.paintRing(face, e, p)
		}
		m.paintChip(face, glyphOf(e.card, m.theme), w, h, p.lit)
		m.stamp(face, p)
		return
	}
	m.paintRing(face, e, p)
	c := m.contentRect(f)
	if o, ok := e.card.(Positioned); ok {
		o.Origin(p.x+c.X, p.y+c.Y-e.over.shift())
	}
	m.keepOrder(e, p.x+c.X, p.y+c.Y, c.W, c.H)
	// The pieces of the top edge: the title from the left, then the line or the status ending at end, then the close mark. A dialog keeps
	// its close mark while it shrinks away, so its title does not move as it goes
	end := w - edgeLead
	forms := titleForms(e.card)
	closing := m.closes(e) && closeShows(w, len(forms) > 0)
	if closing {
		end -= closeW + 2 + edgeGap
	}
	avail := end - edgeLead
	// The card learns whether its line's facts fit the edge before its content is drawn, so the facts it moves into its content show in the
	// same frame as they leave the edge
	l, lined := lineOf(e.card)
	if lined {
		if holder, ok := holderOf(e.card); ok {
			inside, changed := holder.FactsInside(c.W, m.lineFits(e, l, forms, avail))
			if changed {
				e.dirty = true
			}
			if inside {
				l.Facts = nil
			}
		}
	}
	m.content(e, c.W, c.H, (1-p.lit)*contentDim, p.y+c.Y).Draw(face, uv.Rect(c.X, c.Y, c.W, c.H))
	if closing {
		m.paintClose(face, f, m.hover == e && m.hoverEdge == rClose, p.lit)
	}
	title := ""
	if lined {
		title, avail = m.paintLine(face, e, l, forms, avail, end, p.x, p.lit)
	} else {
		e.lineX0, e.lineX1, e.lineAction = 0, 0, ""
		// The title outranks the status: it takes the longest form that fits the edge, and the status takes the room left with the gap kept
		// between them. A frame with no title form that fits keeps no room for one
		kept, tw := 0, 0
		if title, tw = m.titleFit(e, forms, avail); tw > 0 {
			kept = tw + edgeGap
		}
		if sw := m.paintStatus(face, e, end, avail-kept, p.lit); sw > 0 {
			avail -= sw + edgeGap
		}
	}
	m.paintTitle(face, e, title, avail, p.lit)
	focused := e.ws == nil || (shown && e.ws.focus == e && m.overlay == nil)
	switch line, own := footerLine(e.card, footerRoom(w)); {
	case own && !e.closing:
		m.paintFooter(face, e, line, p.x, w, h)
	case focused && !e.closing:
		m.paintHints(face, e, 0, h-1, p.x, w)
	default:
		// The buttons show only on the focused window, so they answer clicks only there
		e.hints = e.hints[:0]
	}
	if !e.closing {
		m.paintSheet(face, e, c, p.x, p.y, p.lit, focused)
	}
	m.stamp(face, p)
}

// ringKey lists the inputs for a card ring: the theme, the size, the focus light and the pointer light, the gradient turn, the cascade
// head or -1, the urgency glow and the share lit now, and the edge that a pointer grips with the pointer perimeter index on that edge or -1.
type ringKey struct {
	look       uint64
	w, h       int
	lit, hover float64
	turn, head int
	urgency    Urgency
	urge       float64
	grip       region
	spot       int
}

// ringCells caches the colors from the last drawn card ring, clockwise from the top left corner, and the key that produced them.
type ringCells struct {
	key    ringKey
	ok     bool
	colors []color.Color
}

// paintRing draws the ring line through the face border cells over the surface. It mixes the ring colors again only when the ring key
// changes.
func (m *Model) paintRing(face screen, e *entry, p placed) {
	t := m.theme
	key := ringKey{look: m.look, w: p.w, h: p.h, lit: p.lit, hover: p.hover, head: -1, spot: -1}
	if p.lit > 0 && m.flowing {
		key.turn = m.turn(2*(p.w+p.h) - 4)
	}
	// The cascade only lights the focused card, and only where the theme can show it
	if m.cascade && e == m.focused() && !t.Plain && m.motion > 0 {
		key.head = int(m.phase * cascadeSpeed)
	}
	if pulse := stepped(e.pulse.Pos, fadeSteps); e.urgency != Calm && pulse > 0 {
		key.urgency, key.urge = e.urgency, pulse*m.beat()
	}
	if m.hover == e && m.hoverGrip {
		key.grip = m.hoverEdge
		if key.grip == rClose {
			key.grip = rTitle
		}
		if key.grip == rLeft || key.grip == rRight || key.grip == rBottom {
			f := e.frame()
			key.spot = perimIndex(p.w, p.h, m.hoverX-f.X, m.hoverY-f.Y)
		}
	}
	r := &e.chrome.ring
	if !r.ok || r.key != key {
		r.colors, r.key, r.ok = m.ringColors(r.colors, key), key, true
	}
	k := 0
	m.perimeter(0, 0, p.w, p.h, func(px, py int, ch string) {
		m.put(face, px, py, ch, uv.Style{Fg: r.colors[k], Bg: t.Surface})
		k++
	})
}

// content returns the card content cells at the given size and dim, and rebuilds them only when the card, size, or dim changed. When
// only some lines in a view changed, such as a transcript growing at its end or a spinner turning, content draws and tints again only the
// rows with changed lines.
func (m *Model) content(e *entry, w, h int, dim float64, top int) *uv.Buffer {
	// A picture takes a dim by screen rows, so partly dimmed content that moved to other rows is dimmed again
	if e.top != top && dim > 0 && dim < contentDim {
		e.dim = -1
	}
	e.top = top
	fresh := e.raw.Buffer == nil
	resized := !fresh && (e.raw.Width() != w || e.raw.Height() != h)
	switch {
	case resized && m.holding(e):
		e.raw.Resize(w, h)
		e.dirty, e.dim, e.view, e.drawn = true, -1, "", e.drawn[:0]
	case fresh || resized || e.dirty:
		if fresh {
			e.raw = screen{uv.NewBuffer(w, h)}
		} else {
			e.raw.Resize(w, h)
		}
		if p, ok := e.card.(Painter); ok {
			e.raw.Clear()
			p.Paint(e.raw.Buffer)
			e.view, e.dim, e.drawn = "", -1, e.drawn[:0]
			e.dirty = false
			break
		}
		view := m.viewOf(e, w, h)
		if fresh || resized || view != e.view {
			if fresh || resized || !m.redraw(e, view, w, h) {
				e.raw.Clear()
				drawText(e.raw, view, e.raw.Bounds())
				e.dim = -1
				m.drewLines(e, view, h)
			}
			e.view = view
		}
		e.dirty = false
	}
	if e.dim != dim {
		if e.tinted.Buffer == nil {
			e.tinted = screen{uv.NewBuffer(w, h)}
		} else {
			e.tinted.Resize(w, h)
		}
		for y := range e.raw.Lines {
			copy(e.tinted.Lines[y], e.raw.Lines[y])
		}
		m.tint(e.tinted, dim, 0, len(e.tinted.Lines), top)
		e.dim = dim
	} else {
		for _, y := range e.redrawn {
			copy(e.tinted.Lines[y], e.raw.Lines[y])
			m.tint(e.tinted, dim, y, y+1, top)
		}
	}
	e.redrawn = e.redrawn[:0]
	return e.tinted.Buffer
}

// overflow is the scrolling that the manager gives a card when the card's view draws more rows than its content box, such as a dialog
// taller than a small terminal. on is true once the view drew more rows at the box's size, and from then on the card draws without the
// rail's columns at the box's right edge, where the manager's scrollbar shows. The rail stays reserved for as long as the box keeps its
// size, so nothing moves when the bar comes and goes. top is the first visible row, total is the view's row count at the last drawing,
// grip is the scrollbar's pointer state, and side has the rows laid beside the bar at the last drawing.
type overflow struct {
	on         bool
	w, h       int
	top, total int
	grip       render.Grip
	side       render.Scrolled
	turns      *wheel.Wheel
}

func wheelStep(w **wheel.Wheel, msg tea.MouseWheelMsg, now time.Time) int {
	dir := 0
	switch msg.Button {
	case tea.MouseWheelUp:
		dir = -1
	case tea.MouseWheelDown:
		dir = 1
	default:
		return 0
	}
	if *w == nil {
		*w = wheel.New()
	}
	return (*w).Step(dir, msg.Mod&(tea.ModCtrl|tea.ModShift|tea.ModAlt) != 0, now)
}

// bar returns the scrollbar beside an overflowing view, lit where the pointer is on it.
func (o *overflow) bar() render.Scrollbar {
	return o.grip.On(render.Scrollbar{Height: o.h, Total: o.total, Offset: o.top, Visible: o.h})
}

// onRail reports whether a content cell lies on an overflowing view's scrollbar rail.
func (o *overflow) onRail(x, y int) bool {
	return o.on && o.total > o.h && x >= o.w-space.Rail && x < o.w && y >= 0 && y < o.h
}

// shift returns the rows scrolled out of view above the box, which a content row adds to become the card's own row.
func (o *overflow) shift() int {
	if !o.on {
		return 0
	}
	return o.top
}

// scrollTo shows the view's rows from row top on and reports whether the visible rows moved.
func (o *overflow) scrollTo(top int) bool {
	top = min(max(top, 0), max(o.total-o.h, 0))
	moved := top != o.top
	o.top = top
	return moved
}

// viewOf returns the card's view for a content box w by h. A view that draws more rows than the box is drawn again without the rail's
// columns, and its visible rows show beside the manager's scrollbar, so every row can be reached at any terminal size.
func (m *Model) viewOf(e *entry, w, h int) string {
	o := &e.over
	if o.w != w || o.h != h {
		o.on, o.w, o.h = false, w, h
		o.grip.Drop()
	}
	if !o.on {
		view := e.card.View(w, h)
		if w < render.ScrollbarWidth || strings.Count(view, "\n") < h {
			o.total = 0
			return view
		}
		o.on = true
	}
	lines := strings.Split(e.card.View(w-space.Rail, h), "\n")
	if len(lines) <= h {
		o.on, o.total, o.top = false, 0, 0
		o.grip.Drop()
		return e.card.View(w, h)
	}
	o.total = len(lines)
	o.scrollTo(o.top)
	return strings.Join(o.side.Lay(o.bar(), lines[o.top:], w, m.theme), "\n")
}

// overMouse takes the mouse on an overflowing view's scrollbar, given in content cells, and reports whether it took it: a press on the rail
// pages or grabs the thumb, a move while the thumb is held drags it wherever the pointer is, and the release releases it. A wheel turn
// scrolls the view's rows, unless the card scrolls one of its own panes under the pointer (Wheeler). Anything else passes to the card,
// and its rows move down by the rows scrolled out of sight.
func (m *Model) overMouse(e *entry, msg tea.MouseMsg, x, y int) (tea.Cmd, bool) {
	o := &e.over
	if !o.on {
		return nil, false
	}
	moved := false
	switch msg := msg.(type) {
	case tea.MouseClickMsg:
		if !o.onRail(x, y) {
			return nil, false
		}
		if msg.Button == tea.MouseLeft {
			switch hit, top := o.grip.Press(o.bar(), y); hit {
			case render.ScrollPageUp:
				o.scrollTo(o.top - max(o.h-1, 1))
			case render.ScrollPageDown:
				o.scrollTo(o.top + max(o.h-1, 1))
			case render.ScrollJump:
				o.scrollTo(top)
			}
			moved = true
		}
	case tea.MouseMotionMsg:
		top, held := o.grip.Drag(o.bar(), y, msg.Button == tea.MouseLeft)
		if !held {
			return nil, false
		}
		moved = o.scrollTo(top) || true
	case tea.MouseReleaseMsg:
		if !o.grip.Release() {
			return nil, false
		}
		moved = true
	case tea.MouseWheelMsg:
		if o.total <= o.h || !o.onRail(x, y) && wheels(e.card, x, y+o.top) {
			return nil, false
		}
		if step := wheelStep(&o.turns, msg, m.now()); step != 0 {
			moved = o.scrollTo(o.top + step)
		}
		if !moved {
			m.unmoved = true
		}
	default:
		return nil, false
	}
	if moved {
		e.dirty = true
		return m.wake(), true
	}
	return nil, true
}

// Whether a line drawn into a row draws the same cells on its own as within its view, found out the first time it is asked
const (
	unread int8 = iota
	alone
	leaning
)

// drewLines records the lines of a view that was just drawn in full, so the next view can be drawn again only where its lines differ. The
// check for whether each line draws the same cells on its own runs only when a later view asks, and its answer stays for a line that did
// not change, because the answer depends only on that line.
func (m *Model) drewLines(e *entry, view string, h int) {
	if len(e.clean) != len(e.drawn) {
		e.drawn, e.clean = e.drawn[:0], e.clean[:0]
	}
	rest, more := view, true
	for y := 0; y < h; y++ {
		line := ""
		if more {
			line, rest, more = strings.Cut(rest, "\n")
		}
		switch {
		case y >= len(e.drawn):
			e.drawn, e.clean = append(e.drawn, line), append(e.clean, unread)
		case e.drawn[y] != line:
			e.drawn[y], e.clean[y] = line, unread
		default:
			// The line is unchanged, but storing this copy keeps a piece of this view so the earlier views can be freed
			e.drawn[y] = line
		}
	}
	e.drawn, e.clean = e.drawn[:h], e.clean[:h]
}

// redraw draws again only the content rows with lines that differ from the drawn lines. It draws nothing and returns false when the view
// cannot be drawn row by row: when the rows were not drawn at this size, or when a line leans on the previous line or leaves a style, a
// link or a riding sequence open for the next line.
func (m *Model) redraw(e *entry, view string, w, h int) bool {
	if len(e.drawn) != h || len(e.clean) != h {
		return false
	}
	m.lines = m.lines[:0]
	// The lines are pieces of the view, and clearing them after the draw frees the view
	defer func() { clear(m.lines) }()
	rest, more := view, true
	for y := 0; y < h; y++ {
		line := ""
		if more {
			line, rest, more = strings.Cut(rest, "\n")
		}
		if line == e.drawn[y] {
			if e.clean[y] == unread {
				e.clean[y] = leaning
				if selfContained(line) {
					e.clean[y] = alone
				}
			}
			if e.clean[y] != alone {
				return false
			}
		} else if !selfContained(line) {
			return false
		}
		m.lines = append(m.lines, line)
	}
	for y, line := range m.lines {
		if line == e.drawn[y] {
			// Storing this copy keeps a piece of this view, so the earlier views can be freed
			e.drawn[y] = line
			continue
		}
		drawText(e.raw, line, uv.Rect(0, y, w, 1))
		e.drawn[y], e.clean[y] = line, alone
		e.redrawn = append(e.redrawn, y)
	}
	return true
}

// selfContained reports whether a line in a view draws the same cells on its own as inside the full view. The line must not start with a
// zero-width mark that would join the last cell on the previous line, must finish every sequence, and must close every style, link and
// riding sequence before the line ends.
func selfContained(line string) bool {
	p := ansi.GetParser()
	defer ansi.PutParser(p)
	var (
		state   byte
		style   uv.Style
		link    uv.Link
		printed bool
		riding  bool
	)
	for str := line; len(str) > 0; {
		seq, width, n, next := ansi.DecodeSequence(str, state, p)
		if n == 1 && seq[0] > 0x1f && seq[0] < 0x7f && len(str) > 1 && str[1] >= 0xc0 {
			if cluster, cw := ansi.FirstGraphemeCluster(str, ansi.GraphemeWidth); len(cluster) > 1 {
				seq, width, n = cluster, cw, len(cluster)
			}
		}
		switch {
		case width > 0:
			printed, riding = true, false
		case ansi.HasCsiPrefix(seq) && p.Command() == 'm':
			uv.ReadStyle(p.Params(), &style)
		case ansi.HasOscPrefix(seq) && p.Command() == 8:
			uv.ReadLink(p.Data(), &link)
		case len(seq) > 0 && seq[0] >= 0xc0:
			if !printed {
				return false
			}
		case (ansi.HasApcPrefix(seq) || ansi.HasDcsPrefix(seq) || ansi.HasSosPrefix(seq) || ansi.HasPmPrefix(seq)) && len(seq) >= 2 &&
			seq[len(seq)-1] == '\\' && seq[len(seq)-2] == ansi.ESC:
			riding = true
		}
		state = next
		str = str[n:]
	}
	return state == 0 && style.IsZero() && link == (uv.Link{}) && !riding
}

// drawText draws styled text into the area of buf without what unhide removes. Every view, view line and edge piece the manager draws from
// text goes through it, so text quoted from anywhere shows the way it reads.
func drawText(buf uv.Screen, text string, area uv.Rectangle) {
	uv.NewStyledString(unhide(text)).Draw(buf, area)
}

// unhide returns text without what would make a terminal show it other than it reads: a carriage return that no line feed follows, which
// takes the write position back to the start of the row so the text after it covers the text before it, a C1 control, which a terminal
// can obey as the start of a sequence, and the bidirectional controls and TAG characters that term.StripToolMetadata removes, which
// reorder text or hide it. A carriage return before a line feed stays, and so do an emoji tag sequence such as a flag, zero width joiners
// and combining marks. Text with none of these returns unchanged after one pass over its bytes, with no allocation. Otherwise every byte
// that is not UTF-8 becomes U+FFFD first, so the bytes on either side of a removed character never join into a new character.
func unhide(text string) string {
	if !hides(text) {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		switch {
		case r == '\r' && (i+1 == len(text) || text[i+1] != '\n'), r >= 0x80 && r <= 0x9f:
			// Left out: the write position stays where it is, and no C1 control reaches the terminal
		case r == utf8.RuneError && size == 1:
			b.WriteRune(utf8.RuneError)
		default:
			b.WriteString(text[i : i+size])
		}
		i += size
	}
	return term.StripToolMetadata(b.String())
}

// hides reports whether text holds anything unhide removes. It reads bytes, not characters, and stops only at a byte that can start one of
// them: a carriage return, the lead byte of a C1 control (C2 80 to C2 9F), of a bidirectional control (E2 80 AA to E2 80 AE and E2 81 A6
// to E2 81 A9) and of a TAG character (F3 A0 80 80 to F3 A0 81 BF), and the lead byte of the black flag, where it passes over an emoji tag
// sequence whole.
func hides(text string) bool {
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c > '\r' && c < 0xc2 {
			continue
		}
		rest := text[i:]
		switch c {
		case '\r':
			if len(rest) == 1 || rest[1] != '\n' {
				return true
			}
		case 0xc2:
			if len(rest) > 1 && rest[1] >= 0x80 && rest[1] <= 0x9f {
				return true
			}
		case 0xe2:
			if len(rest) > 2 && (rest[1] == 0x80 && rest[2] >= 0xaa && rest[2] <= 0xae || rest[1] == 0x81 && rest[2] >= 0xa6 && rest[2] <= 0xa9) {
				return true
			}
		case 0xf0:
			if n := flagLen(rest); n > 0 {
				i += n - 1
			}
		case 0xf3:
			if len(rest) > 3 && rest[1] == 0xa0 && (rest[2] == 0x80 || rest[2] == 0x81) && rest[3] >= 0x80 && rest[3] <= 0xbf {
				return true
			}
		}
	}
	return false
}

// flagLen returns the length in bytes of the emoji tag sequence that text starts with, or 0 when it starts with none. It is the sequence
// that term.StripTags keeps whole: the black flag (F0 9F 8F B4), one or more tag spec characters U+E0020 to U+E007E (F3 A0 80 A0 to F3 A0
// 81 BE) and the cancel tag U+E007F (F3 A0 81 BF).
func flagLen(text string) int {
	if !strings.HasPrefix(text, "\U0001F3F4") {
		return 0
	}
	for i := 4; i+4 <= len(text) && text[i] == 0xf3 && text[i+1] == 0xa0; i += 4 {
		b2, b3 := text[i+2], text[i+3]
		if b2 == 0x81 && b3 == 0xbf {
			if i > 4 {
				return i + 4
			}
			return 0
		}
		if !(b2 == 0x80 && b3 >= 0xa0 && b3 <= 0xbf || b2 == 0x81 && b3 >= 0x80 && b3 <= 0xbe) {
			return 0
		}
	}
	return 0
}

// linkAt returns the address under a card content cell: the hyperlink painted there, otherwise a web or file address written out in the
// text around the cell.
func (e *entry) linkAt(x, y int) string {
	if e.raw.Buffer == nil {
		return ""
	}
	if c := e.raw.CellAt(x, y); c != nil && c.Width == 0 && x > 0 {
		x--
	}
	c := e.raw.CellAt(x, y)
	if c == nil {
		return ""
	}
	if c.Link.URL != "" {
		return c.Link.URL
	}
	return e.writtenLinkAt(x, y)
}

// Characters that end an address written out in text
const linkBoundary = "<>\"'` "

// linkChar returns the character in a cell and reports whether it can be part of an address written out in text. It reports false when the
// cell is wide, blank or a delimiting character.
func (e *entry) linkChar(x, y int) (byte, bool) {
	c := e.raw.CellAt(x, y)
	if c == nil || c.Width != 1 || len(c.Content) != 1 {
		return 0, false
	}
	ch := c.Content[0]
	return ch, ch >= 0x21 && ch <= 0x7e && !strings.ContainsRune(linkBoundary, rune(ch))
}

// writtenLinkAt returns the web or file address that the row text spells out around a cell, without the trailing sentence punctuation.
func (e *entry) writtenLinkAt(x, y int) string {
	if _, ok := e.linkChar(x, y); !ok {
		return ""
	}
	lo, hi := x, x
	for lo > 0 {
		if _, ok := e.linkChar(lo-1, y); !ok {
			break
		}
		lo--
	}
	for hi < e.raw.Width()-1 {
		if _, ok := e.linkChar(hi+1, y); !ok {
			break
		}
		hi++
	}
	run := make([]byte, 0, hi-lo+1)
	for i := lo; i <= hi; i++ {
		ch, _ := e.linkChar(i, y)
		run = append(run, ch)
	}
	token, at := string(run), x-lo
	start, end := -1, len(token)
	for _, m := range linkScheme.FindAllStringIndex(token, -1) {
		if m[0] > at {
			end = m[0]
			break
		}
		start = m[0]
	}
	if start < 0 {
		return ""
	}
	url := token[start:end]
	for url != "" {
		last := url[len(url)-1]
		if strings.IndexByte(".,;:!?", last) >= 0 {
			url = url[:len(url)-1]
			continue
		}
		opener, closes := linkOpeners[last]
		if !closes || strings.Count(url, string(last)) <= strings.Count(url, string(opener)) {
			break
		}
		url = url[:len(url)-1]
	}
	if at >= start+len(url) {
		return ""
	}
	return url
}

// Start of a web or file address
var linkScheme = regexp.MustCompile(`(?:https?|file)://`)

// linkOpeners maps each closing bracket to its opening bracket. A closing bracket without a matching opening bracket before it is not part
// of an address.
var linkOpeners = map[byte]byte{')': '(', ']': '[', '}': '{'}

// Reports whether a card keeps its last drawing clipped to its frame while its size moves or the screen just resized
func (m *Model) holding(e *entry) bool {
	return m.settling() || m.motion > 0 && !(e.rect.W.Settled() && e.rect.H.Settled())
}

// tint gives the content rows in [from, to) the surface background and fades them toward the surface by dim, and keeps links and picture
// cells intact. A picture drawn in cells takes the dim one band of rows at a time: each picture cell takes the full dim once its band
// arrives and no dim before that, so a card that dims or lights up writes each picture cell once. top is the screen row for the first
// content row.
func (m *Model) tint(s screen, dim float64, from, to, top int) {
	t := m.theme
	// The faded colors stay cached between frames for each dim, so a row drawn again costs one lookup per cell
	fader := func(dim float64) func(color.Color) color.Color {
		faded := m.faded.at(m.look, dim)
		return func(c color.Color) color.Color {
			out, ok := faded[c]
			if !ok {
				out = theme.Mix(c, t.Surface, dim)
				faded[c] = out
				m.faded.size++
			}
			return out
		}
	}
	// lit is how far the card is lit, in fade steps. Between the two ends, a picture is lit by rows from the last row up while the light
	// arrives, the same way it appears with its card
	lit := int(fadeSteps) - int(math.Round(dim/contentDim*fadeSteps))
	var fade, whole func(color.Color) color.Color
	if dim > 0 && !t.Plain {
		fade = fader(dim)
		if lit > 0 {
			whole = fader(contentDim)
		}
	}
	filled := func(c *uv.Cell) bool { return c.Style.Bg != nil && c.Style.Bg != t.Surface }
	for y := max(from, 0); y < min(to, len(s.Lines)); y++ {
		line := s.Lines[y]
		var picture []bool
		if whole != nil {
			picture = pictured(line, filled, &m.marks)
		}
		for i := range line {
			c := &line[i]
			if gfx.Pictured(c) {
				continue
			}
			if c.Width == 0 && c.Content == "" && (i == 0 || line[i-1].Width <= 1) {
				c.Content = " "
				c.Width = 1
			}
			c.Style.Fg = cmp.Or(c.Style.Fg, t.Text)
			c.Style.Bg = cmp.Or(c.Style.Bg, t.Surface)
			if fade == nil {
				continue
			}
			shade := fade
			if picture != nil && picture[i] {
				if lit >= m.band(top+y) {
					continue
				}
				shade = whole
			}
			c.Style.Fg = shade(c.Style.Fg)
			if c.Style.Bg != t.Surface {
				c.Style.Bg = shade(c.Style.Bg)
			}
		}
	}
}

// titleKey is the drawing key for a card's title piece.
type titleKey struct {
	look         uint64
	title        string
	lit, decode  float64
	notch, grips bool
}

// titleWidth returns the columns that a title piece takes in the top edge with the notch and a blank either side. An empty title takes 0
// columns.
func (m *Model) titleWidth(title string) int {
	if title == "" {
		return 0
	}
	return ansi.StringWidth(" " + m.theme.Glyphs.Notch + " " + title + " ")
}

// named returns the columns that each title form takes in the top edge with the notch and a blank either side, measured once for each set
// of forms and theme.
func (c *chrome) named(m *Model, forms []string) []int {
	if !c.measured || c.measuredLook != m.look || !slices.Equal(c.measuredForms, forms) {
		c.measured, c.measuredForms, c.measuredLook = true, slices.Clone(forms), m.look
		c.formWidths = c.formWidths[:0]
		for _, form := range forms {
			c.formWidths = append(c.formWidths, m.titleWidth(form))
		}
	}
	return c.formWidths
}

// titleFit returns the longest title form that fully fits within avail columns with its notch and blanks, and the columns it takes. It
// returns an empty title when no form fits.
func (m *Model) titleFit(e *entry, forms []string, avail int) (string, int) {
	for i, tw := range e.chrome.named(m, forms) {
		if tw > 0 && tw <= avail {
			return forms[i], tw
		}
	}
	return "", 0
}

// chrome caches the card edge drawings between frames: the ring, the title and its width, the status trailer, the buttons, the footer,
// and the label and arming line for the sheet shown on the card.
type chrome struct {
	ring          ringCells
	title         strip[titleKey]
	measured      bool
	measuredForms []string
	measuredLook  uint64
	formWidths    []int
	status        strip[statusKey]
	line          laidLine
	hints         laidHints
	footer        laidFooter
	sheet         strip[sheetKey]
	arming        strip[armingKey]
}

// paintTitle writes the title piece, the notch and the chosen title form with a blank at each end, into the top edge of the face when it
// fits whole within avail columns, and leaves it out otherwise. The title brightens calmly while the card comes into view.
func (m *Model) paintTitle(face screen, e *entry, title string, avail int, lit float64) {
	tw := m.titleWidth(title)
	if i := slices.Index(e.chrome.measuredForms, title); i >= 0 && e.chrome.measuredLook == m.look {
		tw = e.chrome.formWidths[i]
	}
	if tw == 0 || tw > avail {
		return
	}
	// The notch marks the card that takes the keys, so focus shows even where colors do not
	key := titleKey{look: m.look, title: title, lit: lit, decode: e.decode, notch: lit > 0.5,
		grips: m.hover == e && m.hoverGrip && e.ws != nil && (m.hoverEdge == rTitle || m.hoverEdge == rClose)}
	e.chrome.title.of(m, key, func() string {
		t := m.theme
		base := lipgloss.NewStyle().Background(t.Surface)
		notch := strings.Repeat(" ", ansi.StringWidth(t.Glyphs.Notch))
		if key.notch {
			notch = t.Glyphs.Notch
		}
		if key.grips {
			notch = t.Glyphs.Grip
		}
		label := base.Render(" ") +
			base.Foreground(theme.Mix(t.TextDim, t.Accent, lit)).Render(notch+" ") +
			base.Foreground(theme.Mix(t.TextDim, theme.Mix(t.TextDim, t.Text, lit), e.decode)).Bold(lit > 0.5).Render(title) +
			base.Render(" ")
		return label
	}).draw(face, edgeLead, 0)
}

// statusKey is the drawing key for a card's status trailer.
type statusKey struct {
	look uint64
	text string
	lit  float64
}

// paintStatus writes the status trailer, its text with a blank at each end, into the top edge ending at column end when it fits whole within
// limit, and returns its width. A trailer too wide for the limit is left out and takes zero columns.
func (m *Model) paintStatus(face screen, e *entry, end, limit int, lit float64) int {
	s, ok := e.card.(Statuser)
	if !ok {
		return 0
	}
	text := strings.TrimSpace(s.Status())
	if text == "" || ansi.StringWidth(text)+2 > limit {
		return 0
	}
	st := e.chrome.status.of(m, statusKey{look: m.look, text: text, lit: lit}, func() string {
		t := m.theme
		return lipgloss.NewStyle().Background(t.Surface).Foreground(theme.Mix(t.TextDim, t.Ice, lit)).Render(" " + text + " ")
	})
	if st.width == 0 {
		return 0
	}
	st.draw(face, end-st.width, 0)
	return st.width
}

// paintSelection inverts the window's content cells under the current text sweep, leaving the cells that something lies over. A picture
// cell under the sweep becomes a blank in the sweep's colors, so the picture shows only around the sweep: kitty would read the cells'
// inverted colors as another image, and the mark on a cell placed by position would keep the picture drawn over the sweep.
func (m *Model) paintSelection(buf screen) {
	s := m.sel
	if s == nil || !s.moved {
		return
	}
	f := s.e.frame()
	if !m.shows(s.e, f) {
		return
	}
	r := m.contentRect(f)
	// The card's sheet covers part of the content under the sweep. Windows painted over the card cover parts too with their frames: a
	// zoomed or carried tile over a tile, and the floats over a tile or above a float in the pile
	sheet, covered := m.sheetAt(s.e)
	m.over = m.over[:0]
	if ws := s.e.ws; ws != nil {
		for _, o := range ws.tiles {
			if o != s.e && !s.e.floating && (o == ws.zoom || o.held) {
				m.over = append(m.over, o.frame())
			}
		}
		later := !s.e.floating
		for _, o := range ws.floats {
			if o == s.e {
				later = true
			} else if later {
				m.over = append(m.over, o.frame())
			}
		}
	}
	// The layers painted after the sweep cover parts with their frames as well: a dialog, the toasts and the tray. A layer that fades
	// blends with the cells under it, so a sweep lit there would tint it.
	if o := m.overlay; o != nil && o != s.e {
		m.over = append(m.over, o.frame())
	}
	if o := m.parting; o != nil && o != s.e {
		m.over = append(m.over, o.frame())
	}
	for _, tt := range m.toasts {
		if b, _, ok := m.toastBox(tt); ok {
			b.Y -= barHeight
			m.over = append(m.over, b)
		}
	}
	if stepped(m.tray.fade.Pos, fadeSteps) > 0 {
		if b := m.trayFit().frame; b.W >= 3 && b.H >= 3 {
			b.Y -= barHeight
			m.over = append(m.over, b)
		}
	}
	t := m.theme
	for y := 0; y < r.H; y++ {
		for x := 0; x < r.W; x++ {
			if !s.covers(x, y) || covered && sheet.frame.contains(r.X+x, r.Y+y) || within(m.over, r.X+x, r.Y+y) {
				continue
			}
			c := buf.CellAt(r.X+x, r.Y+y+barHeight)
			if c == nil {
				continue
			}
			if gfx.Pictured(c) {
				*c = uv.Cell{Content: " ", Width: 1}
			}
			c.Style.Bg = t.Ice
			c.Style.Fg = t.Bg
		}
	}
}

// paintBackdrop darkens every cell but the field a palette types into and the bell by the veil share, so the overlay stands out. A cell
// picture goes under the veil one band of rows at a time: each cell is fully darkened once its band is under, and unchanged until then, so
// the veil writes each picture cell once while it comes or leaves.
func (m *Model) paintBackdrop(amount float64) {
	if m.theme.Plain {
		return
	}
	t := m.theme
	// The shaded colors stay cached between frames for each veil step, so a backdrop that does not move costs one lookup per cell
	shader := func(dim float64) func(color.Color) color.Color {
		shades := m.dimmed.at(m.look, dim)
		// Cells next to each other mostly share their colors, so the last color shaded is answered without a lookup
		var lastIn, lastOut color.Color
		return func(c color.Color) color.Color {
			if c == lastIn && lastOut != nil {
				return lastOut
			}
			out, ok := shades[c]
			if !ok {
				out = theme.Shade(c, dim)
				shades[c] = out
				m.dimmed.size++
			}
			lastIn, lastOut = c, out
			return out
		}
	}
	shade := shader(backdropDim * amount)
	// clear is how far the veil is off, in fade steps. Between the two ends, a picture goes under the veil by rows and comes out from the
	// last row up while the veil leaves, the same way it appears with its card
	clear := int(fadeSteps) - int(math.Round(amount*fadeSteps))
	var whole func(color.Color) color.Color
	if clear > 0 {
		whole = shader(backdropDim)
	}
	fx, fw := m.fieldBox()
	open := m.docked() != nil
	// The bell answers a click under the veil too, so the veil leaves it bright
	bx, bw := m.bellBox()
	for y := 0; y < m.height; y++ {
		var picture []bool
		if whole != nil && y < len(m.buf.Lines) {
			picture = pictured(m.buf.Lines[y], m.filled, &m.marks)
		}
		for x := 0; x < m.width; x++ {
			field := open && y < barHeight && x >= fx-1 && x <= fx+fw
			if field && x >= fx && x < fx+fw || y < barHeight && x >= bx && x < bx+bw && !m.underField(bx, bx+bw) {
				continue
			}
			c := m.buf.CellAt(x, y)
			if c == nil || c.Width == 0 {
				continue
			}
			// A picture under the veil no longer marks an image with its colors. It becomes the blank cell under it, and the image that the
			// terminal placed over it disappears
			if gfx.Pictured(c) {
				*c = uv.Cell{Content: " ", Width: 1, Style: uv.Style{Bg: c.Style.Bg}}
			}
			darken := shade
			if x < len(picture) && picture[x] {
				if clear >= m.band(y) {
					continue
				}
				darken = whole
			}
			c.Style.Bg = darken(cmp.Or(c.Style.Bg, t.Bg))
			if c.Style.Fg != nil && !field {
				c.Style.Fg = darken(c.Style.Fg)
			}
		}
	}
}

// A notification's text wraps to a third of the screen's width, within toastTextMin and toastTextMax columns, and to no fewer than
// toastTextLeast columns where the screen is too narrow for toastTextMin.
const (
	toastTextLeast = 6
	toastTextMin   = 32
	toastTextMax   = 56
	maxToastLines  = 3
)

// widestMark returns the level marks' maximum width in columns.
func (m *Model) widestMark() int {
	g := m.theme.Glyphs
	return max(ansi.StringWidth(g.Info), ansi.StringWidth(g.Success), ansi.StringWidth(g.Warn), ansi.StringWidth(g.Fail))
}

// markLead returns the column a notification's text starts at after its level mark: space.Lead, or the widest level mark and a blank
// where a style's marks are wider.
func (m *Model) markLead() int { return max(space.Lead, m.widestMark()+1) }

// toastFits reports whether a toast frame w by h fits on the screen, keeping edgeX columns from each side, from the stage's top row down.
func (m *Model) toastFits(w, h int) bool {
	return w <= m.width-2*m.edgeX() && h <= m.height-m.toastTop()
}

// toastRoom reports whether the screen has room for a toast at all: a level mark's chip, which is the marks' maximum width with the full
// inset and a border around it.
func (m *Model) toastRoom() bool {
	return m.toastFits(2+2*m.insetX()+m.widestMark(), 2+2*space.InsetY+1)
}

// noteWidth returns a notification's text wrap width in a frame that takes extra columns besides its border, its inset and its mark lead:
// a third of the screen within toastTextMin and toastTextMax, no wider than the screen allows with edgeX columns kept at each side, and
// never under toastTextLeast.
func (m *Model) noteWidth(extra int) int {
	w := min(max(m.width/3, toastTextMin), toastTextMax)
	room := m.width - 2*m.edgeX() - 2 - 2*m.insetX() - m.markLead() - extra
	return max(min(w, room), toastTextLeast)
}

// wrapNote returns a notification's text in rows of width columns: each of its lines wrapped at its spaces, and a word longer than a row
// broken where the row ends, so no text is cut.
func wrapNote(text string, width int) []string {
	lines := strings.Split(render.Wrap(text, max(width, 1)), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " ")
	}
	return lines
}

// toastBox returns a toast's screen box this frame and its opacity, and false while it is out of sight or the screen has no room for it.
// At rest a toast keeps edgeX columns from the screen's right side. While it slides, it moves toward that side and fades by its slid share.
// The mouse finds a toast in the same box.
func (m *Model) toastBox(tt *toast) (Box, float64, bool) {
	d := m.toastRows(tt)
	slide := min(max(tt.x.Pos, 0), 1)
	x := m.width - m.edgeX() - d.w + int(math.Round(slide*float64(d.w+m.edgeX())))
	y := int(math.Round(tt.y.Pos))
	if slide >= 1 || x >= m.width || y >= m.height || d.w <= 0 {
		return Box{}, 0, false
	}
	return Box{X: x, Y: y, W: d.w, H: d.h}, 1 - slide, true
}

// toastAt returns the toast painted over the screen cell, the toast painted last where two overlap, and nil when no toast is there. A
// toast on its way out is still found, so a click on it stops there.
func (m *Model) toastAt(x, y int) *toast {
	for i := len(m.toasts) - 1; i >= 0; i-- {
		if b, _, ok := m.toastBox(m.toasts[i]); ok && b.contains(x, y) {
			return m.toasts[i]
		}
	}
	return nil
}

// paintToasts draws the toasts stacked in the stage's top right corner, each sliding and fading in and out at the screen's right side. A
// toast is a frame with a border in its level's color, insetX blank columns and space.InsetY blank rows inside the border, and the level
// mark in its own column with the text beside it in the full text color. Wrapped lines hang under the text. Its close mark sits
// in its top edge, lit while the pointer is over the toast. Every toast is as wide as the others, and two toasts are space.Gap rows apart.
// A screen too small for a toast's text with that frame shows the toast as a chip: its level mark alone in the frame.
func (m *Model) paintToasts() {
	for _, tt := range m.toasts {
		b, alpha, ok := m.toastBox(tt)
		if !ok {
			continue
		}
		d := m.toastRows(tt)
		hot := tt == m.toastHot
		face := m.face(b.W, b.H)
		ring := uv.Style{Fg: m.toastRing(tt.note.level, hot), Bg: m.theme.Surface}
		m.perimeter(0, 0, b.W, b.H, func(px, py int, ch string) { m.put(face, px, py, ch, ring) })
		if closeShows(b.W, false) {
			m.paintClose(face, Box{W: b.W, H: b.H}, hot, flag(hot))
		}
		for row := range d.rows {
			d.rows[row].draw(face, 1+d.px, 1+d.py+row)
		}
		m.stamp(face, placed{x: b.X, y: b.Y, w: b.W, h: b.H, alpha: alpha})
	}
}

// toastRing returns a toast's border color: the frame line tinted by the level's color, brighter while the pointer is over the toast.
func (m *Model) toastRing(level Level, hot bool) color.Color {
	t := m.theme
	_, fg := levelLook(level, t)
	if t.Plain {
		if hot {
			return fg
		}
		return t.Steel
	}
	edge := t.Steel
	if hot {
		edge = t.SteelBright
	}
	return theme.Mix(edge, fg, 0.45)
}

// toastKey is a toast's drawing key besides its text and level: the theme and the screen's size, which set its text width, its inset and
// whether its text fits.
type toastKey struct {
	look          uint64
	width, height int
}

// toastLook caches a toast's drawing: the key it was made for, its frame size, the inset inside its border, and one row per text line with
// the mark and the text, as wide as every toast's text, or its chip's single row. A toast with no room on the screen has no size.
type toastLook struct {
	key          toastKey
	ok, chip     bool
	w, h, px, py int
	rows         []strip[toastKey]
}

// toastRows returns the toast's rows at the screen's size, wrapped and styled once for each theme and size: its mark in its own column on
// the first row, and the text beside it on every row. A screen too small for that frame gets the toast's chip, its mark alone in a frame
// with the full inset, and the toast is not shown on a screen too small even for that.
func (m *Model) toastRows(tt *toast) *toastLook {
	key := toastKey{look: m.look, width: m.width, height: m.height}
	d := &tt.drawn
	if d.ok && d.key == key {
		return d
	}
	d.ok, d.key = true, key
	t := m.theme
	base := lipgloss.NewStyle().Background(t.Surface)
	glyph, fg := levelLook(tt.note.level, t)
	lead, textW := m.markLead(), m.noteWidth(0)
	lines := m.noteLines(tt.note, textW)
	if len(lines) > maxToastLines {
		clipped := make([]string, maxToastLines)
		copy(clipped, lines[:maxToastLines])
		last := clipped[maxToastLines-1]
		if textW <= 1 {
			last = "…"
		} else if ansi.StringWidth(last) >= textW {
			last = ansi.Truncate(last, textW-1, "") + "…"
		} else {
			last += "…"
		}
		clipped[maxToastLines-1] = last
		lines = clipped
	}
	d.px, d.py = m.insetX(), space.InsetY
	d.w, d.h, d.chip = 2+2*d.px+lead+textW, 2+2*d.py+len(lines), false
	if !m.toastFits(d.w, d.h) {
		gw := ansi.StringWidth(glyph)
		d.w, d.h, d.chip = 2+2*d.px+gw, 2+2*d.py+1, true
		if !m.toastFits(d.w, d.h) {
			d.w, d.h, d.rows = 0, 0, d.rows[:0]
			return d
		}
		d.rows = slices.Grow(d.rows[:0], 1)[:1]
		d.rows[0].set(m, key, base.Foreground(fg).Bold(true).Render(glyph), gw)
		return d
	}
	d.rows = slices.Grow(d.rows[:0], len(lines))[:len(lines)]
	for row, line := range lines {
		head := base.Render(strings.Repeat(" ", lead))
		if row == 0 {
			head = base.Foreground(fg).Bold(true).Render(glyph) + base.Render(strings.Repeat(" ", lead-ansi.StringWidth(glyph)))
		}
		label := head + base.Foreground(t.Text).Render(line) + base.Render(strings.Repeat(" ", max(textW-ansi.StringWidth(line), 0)))
		d.rows[row].set(m, key, label, lead+textW)
	}
	return d
}

// levelLook returns a level's mark and color, which the toasts, the tray, the bell and the readout show.
func levelLook(level Level, t theme.Theme) (string, color.Color) {
	switch level {
	case Success:
		return t.Glyphs.Success, t.Alive
	case Warn:
		return t.Glyphs.Warn, t.Accent
	case Error:
		return t.Glyphs.Fail, t.Alarm
	}
	return t.Glyphs.Info, t.Ice
}

// Visits every border cell clockwise from the top left corner with its box drawing character
func (m *Model) perimeter(x, y, w, h int, fn func(px, py int, ch string)) {
	b := m.theme.Border
	for i := range w {
		ch := b.Top
		switch i {
		case 0:
			ch = b.TopLeft
		case w - 1:
			ch = b.TopRight
		}
		fn(x+i, y, ch)
	}
	for j := 1; j < h-1; j++ {
		fn(x+w-1, y+j, b.Right)
	}
	for i := w - 1; i >= 0; i-- {
		ch := b.Bottom
		switch i {
		case w - 1:
			ch = b.BottomRight
		case 0:
			ch = b.BottomLeft
		}
		fn(x+i, y+h-1, ch)
	}
	for j := h - 2; j >= 1; j-- {
		fn(x, y+j, b.Left)
	}
}

// Close button in the top edge of the frame: the mark bold on a raised cell with a space either side, brighter as the card is lit and red
// under the pointer
func (m *Model) paintClose(face screen, f Box, hot bool, lit float64) {
	t := m.theme
	st := uv.Style{Fg: theme.Mix(t.TextDim, t.Text, 0.5+0.5*lit), Bg: theme.Mix(t.Surface, t.Steel, 0.7), Attrs: uv.AttrBold}
	switch {
	case hot && t.Plain:
		st = uv.Style{Fg: t.Text, Bg: t.Surface, Attrs: uv.AttrBold | uv.AttrReverse}
	case hot:
		st = uv.Style{Fg: t.Bg, Bg: t.Alarm, Attrs: uv.AttrBold}
	case t.Plain:
		st = uv.Style{Fg: t.Text, Bg: t.Surface, Attrs: uv.AttrBold}
	}
	x := closeX(f)
	// Blank surface cells on both sides separate the button from the line, like every edge piece
	blank := uv.Style{Bg: t.Surface}
	m.put(face, x-1, 0, " ", blank)
	m.put(face, x, 0, " ", st)
	m.put(face, x+1, 0, t.Glyphs.Close, st)
	m.put(face, x+2, 0, " ", st)
	m.put(face, x+closeW, 0, " ", blank)
}

// ringColors writes the ring border colors for key into out, clockwise from the top left corner: the gradient lit by focus with corner
// brackets, an urgency pulse, a hovered grip and the cascade.
func (m *Model) ringColors(out []color.Color, key ringKey) []color.Color {
	t := m.theme
	w, h := key.w, key.h
	n := max(2*(w+h)-4, 0)
	out = slices.Grow(out[:0], n)[:n]
	edge := theme.Mix(t.Steel, t.SteelBright, key.hover)
	if key.urge > 0 {
		edge = theme.Mix(edge, m.urgencyColor(key.urgency), key.urge)
	}
	var ring []color.Color
	if key.lit > 0 {
		ring = m.ring(n)
	}
	for k := range out {
		c := edge
		if key.lit > 0 {
			c = ring[(k+key.turn)%len(ring)]
			if key.lit < 1 {
				c = theme.Mix(edge, c, key.lit)
			}
			if bracket(k, w, h) {
				c = theme.Mix(c, t.Accent, key.lit)
			}
		}
		if key.grip != rNone && sideOf(k, w, h) == key.grip {
			amount := 0.5 + 0.5*key.hover
			if key.spot >= 0 {
				amount *= 0.25 + 0.75*math.Exp(-math.Abs(float64(k-key.spot))/gripReach)
			}
			c = theme.Mix(c, t.Ice, amount)
		}
		if key.head >= 0 {
			c = theme.Mix(c, t.Ice, cascadeIntensity(n, k, key.head)*cascadeBreath)
		}
		out[k] = c
	}
	return out
}

// flowStride sets how a ring turns: one cell at a time for rings up to this many cells around, and in strides of n/flowStride cells past
// that. Neighboring cells on a long gradient differ by less than a shade, so turning that ring cell by cell would redraw every row that the
// card spans many times a second for a change that no user sees.
const flowStride = 64

// turn returns the gradient offset around a ring of n cells at the current frame phase, with the same pace on every ring.
func (m *Model) turn(n int) int {
	turn := int(m.phase)
	return turn - turn%max(1, n/flowStride)
}

// bracket reports whether perimeter index k lies on the top left or bottom right frame corner bracket.
func bracket(k, w, h int) bool {
	perim := 2*(w+h) - 4
	arm := min(3, w-1)
	corner := w + h - 2
	switch {
	case k < arm, k >= corner && k < corner+arm:
		return true
	case h > 2 && (k == perim-1 || k == corner-1):
		return true
	}
	return false
}

// Share of an urgency pulse lit right now, full when motion is off
func (m *Model) beat() float64 {
	if m.motion == 0 {
		return 1
	}
	return 0.55 + 0.45*math.Sin(m.phase*pulseSpeed)
}

// Cascade intensity at perimeter index k, brightest at the comet head and fading along its tail
func cascadeIntensity(perim, k, head int) float64 {
	if perim <= 0 {
		return 0
	}
	d := k - head
	d = ((d % perim) + perim) % perim
	if d > perim/2 {
		d = perim - d
	}
	return math.Exp(-float64(d) / cascadeTail)
}

// Clockwise perimeter index of the border cell nearest a point in frame coordinates
func perimIndex(w, h, px, py int) int {
	perim := max(2*(w+h)-4, 1)
	px, py = min(max(px, 0), w-1), min(max(py, 0), h-1)
	top, bottom, left, right := py, h-1-py, px, w-1-px
	switch nearest := min(top, bottom, left, right); {
	case nearest == top:
		return px % perim
	case nearest == right:
		return (w - 1 + py) % perim
	case nearest == bottom:
		return (2*w + h - 3 - px) % perim
	}
	return (2*w + 2*h - 4 - py) % perim
}

func (m *Model) urgencyColor(u Urgency) color.Color {
	if u == Alarm {
		return m.theme.Alarm
	}
	return m.theme.Pulse
}

// maxRings is the maximum number of ring lengths with a cached gradient, which covers the idle cards. A card that grows on screen passes
// through more lengths, and the cache drops every gradient at once when it is full.
const maxRings = 16

// ring returns the gradient ring of n colors for a border with that perimeter, cached per length, or the still ring when the gradient does
// not flow.
func (m *Model) ring(n int) []color.Color {
	if !m.flowing {
		return m.stillRing
	}
	n = max(n, 1)
	if r, ok := m.rings[n]; ok {
		return r
	}
	r := theme.Ring(n, m.theme.Ring...)
	if len(r) == 0 {
		r = []color.Color{m.theme.Ice}
	}
	if len(m.rings) >= maxRings {
		clear(m.rings)
	}
	m.rings[n] = r
	return r
}

// cursor returns the terminal cursor for the palette input, otherwise for the overlay or focused card in screen space. It returns nil when
// the cursor is hidden or the window is blurred.
func (m *Model) cursor() *tea.Cursor {
	if m.blurred {
		return nil
	}
	if m.docked() != nil {
		if m.caret < 0 {
			return nil
		}
		return tea.NewCursor(m.caret, 0)
	}
	e := m.overlay
	if e == nil {
		e = m.focused()
		if c, on := m.sheetCursor(e); on {
			return c
		}
	}
	if e == nil {
		return nil
	}
	cz, ok := e.card.(Cursorer)
	if !ok {
		return nil
	}
	c := cz.Cursor()
	if c == nil {
		return nil
	}
	f := e.frame()
	if !m.shows(e, f) {
		return nil
	}
	r := m.contentRect(f)
	out := *c
	out.X, out.Y = r.X+c.X, r.Y+barHeight+c.Y-e.over.shift()
	if !r.contains(out.X, out.Y-barHeight) {
		return nil
	}
	if s, on := m.sheetAt(e); on && e != m.overlay && s.frame.contains(out.X, out.Y-barHeight) {
		return nil
	}
	return &out
}

// maxGlyphs is the maximum number of graphemes with a cached measured cell, which covers the chrome and the bar words. Text with more
// graphemes clears the cache at once.
const maxGlyphs = 4096

// Writes one styled grapheme, reusing the measured cell for that grapheme
func (m *Model) put(buf screen, x, y int, s string, st uv.Style) {
	if x < 0 || y < 0 {
		return
	}
	c, ok := m.glyphs[s]
	if !ok {
		// The clone is separate from the source text, so the cached cell does not keep that text alive
		s = strings.Clone(s)
		nc := uv.NewCell(buf.WidthMethod(), s)
		if nc == nil {
			return
		}
		c = *nc
		if len(m.glyphs) >= maxGlyphs {
			clear(m.glyphs)
		}
		m.glyphs[s] = c
	}
	c.Style = st
	buf.SetCell(x, y, &c)
}

// shadeCache caches the colors that one color change produces at each requested strength, such as a fade toward the surface by a dim.
// The colors stay between frames while the theme stays, and the cache drops them all at once when they number more than maxShades.
type shadeCache struct {
	look uint64
	size int
	by   map[float64]map[color.Color]color.Color
}

// at returns the color map for amount under the theme. The caller adds new colors to the map and counts them in size.
func (s *shadeCache) at(look uint64, amount float64) map[color.Color]color.Color {
	if s.by == nil || s.look != look || s.size > maxShades {
		s.by, s.look, s.size = map[float64]map[color.Color]color.Color{}, look, 0
	}
	made := s.by[amount]
	if made == nil {
		made = map[color.Color]color.Color{}
		s.by[amount] = made
	}
	return made
}

// Cell buffer that measures text by grapheme width so it matches lipgloss
type screen struct {
	*uv.Buffer
}

// Reuses the cell buffer between frames, reallocating only when the screen changes size
func (m *Model) frame() screen {
	if m.buf.Buffer == nil || m.buf.Width() != m.width || m.buf.Height() != m.height {
		m.buf = screen{uv.NewBuffer(m.width, m.height)}
	}
	return m.buf
}

func (screen) WidthMethod() uv.WidthMethod { return uv.WidthMethod(ansi.GraphemeWidth) }

// paintHints paints the card's buttons into its bottom edge and records the columns each covers. The one enter presses is lit, and each
// shows the key that presses it after its label (buttonKeys). In an edge too narrow for every button the first, which enter presses, and
// the last, the way out, stay while the buttons between them go from the right. A button is never cut. When the remaining buttons are
// still too wide, the row slides to keep the lit button visible, with an arrow on each side that has more, and a button too wide for the
// row with no other button leaves the row empty.
func (m *Model) paintHints(face screen, e *entry, x0, y, sx, w int) {
	hints := hintsOf(e.card)
	keyed := m.buttonKeys(e, hints)
	var said strings.Builder
	for _, k := range keyed {
		said.WriteString(k.chord + "\x00")
	}
	key := hintsKey{look: m.look, keys: m.keys.Version(), lang: lang.Version(), w: w, button: e.button, first: e.first, hovered: m.hover == e,
		keyed: said.String()}
	if key.hovered {
		key.hot = m.hintHot
	}
	c := &e.chrome.hints
	if c.row.stale(key) || !slices.Equal(c.from, hints) {
		m.layHints(c, hints, keyed, key)
		c.from = append(c.from[:0], hints...)
	}
	e.buttons = append(e.buttons[:0], c.buttons...)
	e.button, e.first = c.button, c.first
	e.hints = e.hints[:0]
	for _, s := range c.spans {
		e.hints = append(e.hints, hintSpan{x0: sx + x0 + s.x0, x1: sx + x0 + s.x1, id: s.id})
	}
	if c.row.width > 0 {
		c.row.draw(face, x0+edgeLead, y)
	}
}

// buttonKey is the key that presses one card button: the chord in legend spelling, which is empty when the button has no key, and
// whether the manager presses the button on that key itself, which it does for a number and for a key that the card gave the button. The
// keymap presses every other button through the action bound to the key.
type buttonKey struct {
	chord string
	own   bool
}

// buttonDigits lists the number keys that buttons take, in the order they are given out.
const buttonDigits = "1234567890"

// buttonKeys returns the key that presses each card button, in hint order. A button takes one key, and no two buttons on a card take the
// same key. The key is the key that the card gave the button (Hint.Key), otherwise the first key among enter, esc, y and n that the keymap
// binds to the button action, otherwise the key that the card binds to the second action for the button (Hint.By). The first button takes
// enter when no action in the card contexts binds enter. A window on the stage shows the action key for a button that still has no key,
// and every remaining button takes the next free number. Buttons on a dialog or a sheet take only enter, esc, y, n and numbers. A button
// takes a key from the keymap only while pressing that key fires the button action: the card binds the key to that action, or binds the
// key to no action and does not type it. A list row button bound to enter has no key while the open list search bar has enter. While the
// card takes text (TakesText), a number or a letter types, so no button takes a number or a letter, and no button takes a number under
// the open notification tray, because the tray buttons take the numbers.
func (m *Model) buttonKeys(e *entry, hints []Hint) []buttonKey {
	out := make([]buttonKey, len(hints))
	texted := TakesText(e.card)
	// The open tray's buttons take the numbers, so the window under it gives them up
	typing := texted || m.tray.on
	prompt := e.ws == nil || e.host != nil
	used := map[string]bool{}
	take := func(i int, chord string, own bool) bool {
		if chord == "" || used[chord] {
			return false
		}
		used[chord], out[i] = true, buttonKey{chord: chord, own: own}
		return true
	}
	// The action that the card binds each key to now (bound), looked up once per key
	binds := map[string]string{}
	bound := func(chord string) string {
		id, known := binds[chord]
		if !known {
			id = m.bound(e, keys.Press(chord))
			binds[chord] = id
		}
		return id
	}
	// fires reports whether the key pressed now fires the action. The card binds the key to that action, or it binds the key to no action
	// and does not type it, which leaves the key to the manager and the global keys
	fires := func(chord, action string) bool {
		if chord == "" {
			return false
		}
		if id := bound(chord); id != "" {
			return id == action
		}
		return !texted || keys.Press(chord).Text == ""
	}
	pressable := func(i int) bool { return hints[i].Action != "" && m.buttonLabel(hints[i]) != "" }
	first := -1
	for i := range hints {
		if !pressable(i) {
			continue
		}
		if first < 0 {
			first = i
		}
		if given, ok := givenKey(hints[i].Key); ok && !typing && take(i, given, true) {
			continue
		}
		if key := m.keys.Pressed(hints[i].Action); fires(key, hints[i].Action) && take(i, key, false) {
			continue
		}
		// The card runs the button on a second action, so the key that the card binds to that action presses the button
		if by := hints[i].By; by != "" {
			if key := m.keys.Pressed(by); key != "" && bound(key) == by {
				take(i, key, false)
			}
		}
	}
	if enter := keys.Format("enter"); first >= 0 && out[first].chord == "" && !raw(e.card) && bound(enter) == "" {
		take(first, enter, false)
	}
	for i := range hints {
		if !pressable(i) || out[i].chord != "" {
			continue
		}
		if !prompt {
			if key := m.keys.Display(hints[i].Action); fires(key, hints[i].Action) && take(i, key, false) {
				continue
			}
		}
		if typing {
			continue
		}
		for _, digit := range buttonDigits {
			if take(i, string(digit), true) {
				break
			}
		}
	}
	return out
}

// givenKey returns the key that a card gave its button, in legend spelling. It returns false when a button cannot take the key: any key
// other than y, n and the numbers.
func givenKey(key string) (string, bool) {
	chord, err := keys.Parse(key)
	if err != nil || chord != "y" && chord != "n" && !keys.Button(chord) {
		return "", false
	}
	return keys.Format(chord), true
}

// pressed returns the button action that the key press fires through the manager: the button with the pressed number, or with the
// pressed key that its card gave it. It reports false on any other key, and while the card bottom edge has no buttons.
func (m *Model) pressed(target *entry, msg tea.KeyPressMsg) (string, bool) {
	if len(target.buttons) == 0 {
		return "", false
	}
	hints := hintsOf(target.card)
	chords := keys.Chords(msg)
	for i, k := range m.buttonKeys(target, hints) {
		if !k.own {
			continue
		}
		for _, chord := range chords {
			if keys.Format(chord) == k.chord {
				return hints[i].Action, true
			}
		}
	}
	return "", false
}

// hintsKey lists the inputs for the card bottom edge buttons besides the hints: the theme, the keys and the language for their words, the
// width, the selected button and the first visible button, whether the pointer is over the card and the button under it, and the key for
// each button.
type hintsKey struct {
	look, keys, lang uint64
	w, button, first int
	hovered          bool
	hot              string
	keyed            string
}

// laidHints caches the last button layout for a card: the source hints, the row the buttons draw, the actions in order, the selected
// button and the first visible button, and the columns that each button covers, counted from the frame left edge.
type laidHints struct {
	from          []Hint
	row           strip[hintsKey]
	buttons       []string
	button, first int
	spans         []hintSpan
}

// layHints lays the hints' buttons out for the key: the buttons that show at the width, the selected button and the row they draw, each
// button with its key from keyed. The row has a blank cell at each end and fits the edge between its corners and line cells.
func (m *Model) layHints(c *laidHints, hints []Hint, keyed []buttonKey, key hintsKey) {
	c.buttons, c.spans, c.button, c.first = c.buttons[:0], c.spans[:0], key.button, key.first
	var labels, chords []string
	for i, h := range hints {
		if label := m.buttonLabel(h); label != "" {
			labels = append(labels, label)
			chords = append(chords, keyed[i].chord)
			c.buttons = append(c.buttons, h.Action)
		}
	}
	// The buttons share the edge less its corners and the blank at either end of the row
	room := key.w - 2*edgeLead - 2
	if len(labels) == 0 || room <= 0 {
		c.buttons = c.buttons[:0]
		c.row.set(m, key, "", 0)
		return
	}
	if c.button >= len(labels) {
		c.button = 0
	}
	// span returns a button's width: its label and its key, if the button has a key, with a blank at each end
	span := func(i int) int {
		width := ansi.StringWidth(labels[i]) + 2
		if chords[i] != "" {
			width += ansi.StringWidth(chords[i]) + 1
		}
		return width
	}
	total := 0
	for i := range labels {
		total += span(i)
	}
	// When the row is too narrow for every button, the buttons between the first and the last are dropped from the right until the row
	// fits, and the selected button moves with the rest
	if n := len(labels); total > room {
		at := c.button
		for i := n - 2; i >= 1 && total > room; i-- {
			total -= span(i)
			labels, chords, c.buttons = slices.Delete(labels, i, i+1), slices.Delete(chords, i, i+1), slices.Delete(c.buttons, i, i+1)
			switch {
			case at == i:
				at = 0
			case at > i:
				at--
			}
		}
		c.button = at
	}
	n := len(labels)
	first, last := min(c.first, c.button), 0
	backW, forwardW := ansi.StringWidth(m.theme.Glyphs.Back)+1, ansi.StringWidth(m.theme.Glyphs.Forward)+1
	for {
		used := 0
		if first > 0 {
			used = backW
		}
		for last = first; last < n; last++ {
			more := 0
			if last+1 < n {
				more = forwardW
			}
			if width := span(last); used+width+more <= room {
				used += width
			} else if last == first {
				// A button shows whole with its key and its blanks or not at all, so a button too wide for the row on its own leaves the row
				// without any buttons
				c.buttons, c.spans = c.buttons[:0], c.spans[:0]
				c.row.set(m, key, "", 0)
				return
			} else {
				break
			}
		}
		if c.button < last {
			break
		}
		first++
	}
	c.first = first
	t := m.theme
	base := lipgloss.NewStyle().Background(t.Surface)
	dim := base.Foreground(t.TextDim)
	var sb strings.Builder
	// Columns counted from the left edge of the frame the buttons sit in, after the corner, the line and the row's leading blank
	const start = edgeLead + 1
	col := start
	sb.WriteString(base.Render(" "))
	arrow := func(glyph string, to int) {
		sb.WriteString(dim.Render(glyph))
		w := ansi.StringWidth(glyph)
		c.spans = append(c.spans, hintSpan{x0: col, x1: col + w, id: buttonAt + strconv.Itoa(to)})
		col += w
	}
	if first > 0 {
		arrow(t.Glyphs.Back+" ", first-1)
	}
	for i := first; i < last; i++ {
		st, chord := dim, base.Foreground(theme.Mix(t.TextDim, t.Surface, 0.45))
		switch {
		case i == c.button && t.Plain:
			st = base.Foreground(t.Text).Bold(true).Reverse(true)
			chord = st.Bold(false)
		case i == c.button:
			st = lipgloss.NewStyle().Foreground(t.Bg).Background(t.Ice).Bold(true)
			chord = lipgloss.NewStyle().Foreground(theme.Mix(t.Bg, t.Ice, 0.35)).Background(t.Ice)
		case key.hovered && key.hot == c.buttons[i]:
			st = base.Foreground(t.Text)
		}
		width := span(i)
		if chords[i] == "" {
			sb.WriteString(st.Render(" " + labels[i] + " "))
		} else {
			sb.WriteString(st.Render(" "+labels[i]) + chord.Render(" "+chords[i]) + st.Render(" "))
		}
		c.spans = append(c.spans, hintSpan{x0: col, x1: col + width, id: c.buttons[i]})
		col += width
	}
	if last < n {
		arrow(" "+t.Glyphs.Forward, last)
	}
	sb.WriteString(base.Render(" "))
	c.row.set(m, key, sb.String(), col-start+2)
}

// buttonLabel returns the button word, its own label or the action label, with a capital first letter.
func (m *Model) buttonLabel(h Hint) string {
	label := h.Label
	if label == "" {
		if a, ok := m.keys.Action(h.Action); ok {
			label = a.LabelText()
		}
	}
	first, size := utf8.DecodeRuneInString(label)
	if size == 0 {
		return ""
	}
	return lang.Upper(string(first)) + label[size:]
}

// paintFooter writes the card footer, its status, into the bottom edge on the frame surface, with one part from the left corner and one
// part up to the right corner and the border between them, and records the spans that a click fires. A card with a footer lists its
// important keys in the footer, so no legend is painted over the footer.
func (m *Model) paintFooter(face screen, e *entry, line FooterLine, sx, w, h int) {
	e.hints, e.buttons = e.hints[:0], e.buttons[:0]
	room := footerRoom(w)
	c := &e.chrome.footer
	key := footerKey{look: m.look, left: line.Left, right: line.Right, room: room}
	if c.left.stale(key) || c.right.stale(key) {
		m.layFooter(c, key)
	}
	lw, rw := c.lw, c.rw
	// Each part's text starts after the corner, the line and the part's leading blank, and ends before the same at the right
	leftAt, rightAt := edgeLead+1, w-edgeLead-1-rw
	if lw > 0 {
		c.left.draw(face, leftAt-1, h-1)
	}
	if rw > 0 {
		c.right.draw(face, rightAt-1, h-1)
	}
	for _, s := range line.Spans {
		at, limit := leftAt, lw
		if s.Right {
			at, limit = rightAt, rw
		}
		if s.Action != "" && s.X0 < s.X1 && s.X1 <= limit {
			e.hints = append(e.hints, hintSpan{x0: sx + at + s.X0, x1: sx + at + s.X1, id: s.Action})
		}
	}
}

// footerRoom returns the columns the two parts of a footer share on a bottom edge w wide: the edge less its corners, the blank at either
// end of both parts and the line kept between them.
func footerRoom(w int) int { return w - 2*edgeLead - 4 - edgeGap }

// footerOf returns the card footer, or the shown tab footer for a tab group. It returns false when the card does not implement Footer.
func footerOf(c Card) (Footer, bool) {
	if g, grouped := c.(*Tabs); grouped {
		return footerOf(g.current())
	}
	f, ok := c.(Footer)
	return f, ok
}

// footerLine returns the footer line that the card paints into its bottom edge at the room. It returns false when the card has no footer
// or nothing to show there now, and then the edge keeps the buttons.
func footerLine(c Card, room int) (FooterLine, bool) {
	f, ok := footerOf(c)
	if !ok || room <= 0 {
		return FooterLine{}, false
	}
	line := f.Footer(room)
	return line, line.Left != "" || line.Right != ""
}

// lineOf returns the card top edge line, or the shown tab line for a tab group. It returns false when the card does not implement Liner.
func lineOf(c Card) (Line, bool) {
	if g, grouped := c.(*Tabs); grouped {
		return lineOf(g.current())
	}
	if l, ok := c.(Liner); ok {
		return l.Line(), true
	}
	return Line{}, false
}

// holderOf returns the card that shows its line's facts in its content, the shown tab for a tab group. It returns false when the card
// shows its facts only on the edge.
func holderOf(c Card) (FactsHolder, bool) {
	if g, grouped := c.(*Tabs); grouped {
		return holderOf(g.current())
	}
	h, ok := c.(FactsHolder)
	return h, ok
}

// lineFits reports whether the line's doing text, all the line's facts and the title's longest form fit whole together within room columns
// on the entry's top edge, each piece with its blanks and edgeGap line cells between the title and the line. A line without facts fits.
func (m *Model) lineFits(e *entry, l Line, forms []string, room int) bool {
	if len(l.Facts) == 0 {
		return true
	}
	lw := lineWidth(l, len(l.Facts))
	if widths := e.chrome.named(m, forms); len(widths) > 0 && widths[0] > 0 {
		return widths[0]+edgeGap+lw <= room
	}
	return lw <= room
}

// lineKey lists the inputs for a card top edge line.
type lineKey struct {
	look                 uint64
	doing, facts, titles string
	room                 int
	lit                  float64
}

// laidLine is a top edge line as last fitted: the facts it shows, the title form that shows beside it, and its drawn row. The form is -1
// when no form shows.
type laidLine struct {
	shown, form int
	row         strip[lineKey]
}

// paintLine fits the line into room columns beside the title and draws it ending at column end of the face (fitLine): doing with every fact
// beside the title's longest form when they all fit, otherwise doing beside the longest title form that fits and no fact. A click on the
// line's facts opens every fact. A line with a doing text too wide for the room, with its blanks, is left out and leaves the room to the
// title. It records where a click fires the line's action, and returns the title form that shows and the columns it keeps.
func (m *Model) paintLine(face screen, e *entry, l Line, forms []string, room, end, sx int, lit float64) (string, int) {
	widths := e.chrome.named(m, forms)
	key := lineKey{look: m.look, doing: l.Doing, facts: strings.Join(l.Facts, "\x00"), room: room, titles: strings.Join(forms, "\x00"), lit: lit}
	c := &e.chrome.line
	if c.row.stale(key) {
		c.shown, c.form = fitLine(l, widths, room)
		text := m.lineText(l, c.shown, room)
		c.row.set(m, key, text, ansi.StringWidth(text))
		for i := range c.row.cells {
			if cell := &c.row.cells[i]; cell.Width > 0 && cell.Style.Bg == nil {
				cell.Style.Bg = m.theme.Surface
			}
		}
	}
	title, kept := "", room
	if c.form >= 0 && c.form < len(forms) {
		title, kept = forms[c.form], widths[c.form]
	}
	e.lineX0, e.lineX1, e.lineAction = 0, 0, ""
	if c.row.width == 0 {
		return title, room
	}
	at := end - c.row.width
	c.row.draw(face, at, 0)
	if l.Action != "" && c.shown > 0 {
		e.lineX0, e.lineX1, e.lineAction = sx+at, sx+at+c.row.width, l.Action
	}
	return title, kept
}

// lineSep separates the parts of a top edge line.
const lineSep = " · "

// lineWidth returns the columns that the line takes with n facts shown, a blank at each end. A line without text takes 0 columns.
func lineWidth(l Line, n int) int {
	w, parts := 2, 0
	if l.Doing != "" {
		w += ansi.StringWidth(l.Doing)
		parts++
	}
	for _, f := range l.Facts[:n] {
		if parts > 0 {
			w += ansi.StringWidth(lineSep)
		}
		w += ansi.StringWidth(f)
		parts++
	}
	if parts == 0 {
		return 0
	}
	return w
}

// fitLine returns how many facts show, all of them or none, and which title form shows beside the line, with the title forms' widths given
// longest first. The form is -1 when no form shows. The facts show only beside the title's longest form, or on an edge without a title,
// when doing and all the facts fit whole there with it (Model.lineFits). Otherwise no fact shows, and doing takes the room beside the
// longest form that fits with it. A doing text too wide for the room leaves the line out, and the title takes the widest form that fits
// the room alone. No single fact is ever left out, so the facts never show some and hide others.
func fitLine(l Line, titles []int, room int) (shown, form int) {
	fits := func(n, tw int) bool {
		lw := lineWidth(l, n)
		switch {
		case tw == 0:
			return lw <= room
		case lw == 0:
			return tw <= room
		}
		return tw+edgeGap+lw <= room
	}
	if !fits(0, 0) {
		for i, tw := range titles {
			if tw > 0 && tw <= room {
				return 0, i
			}
		}
		return 0, -1
	}
	if all := len(l.Facts); all > 0 {
		switch {
		case len(titles) == 0 || titles[0] == 0:
			if fits(all, 0) {
				return all, -1
			}
		case fits(all, titles[0]):
			return all, 0
		}
	}
	for i, tw := range titles {
		if tw > 0 && fits(0, tw) {
			return 0, i
		}
	}
	return 0, -1
}

// lineText returns the line's text with n facts and a blank at each end, and an empty text when the line has nothing to say or does not
// fit whole within room, which happens only when the doing text on its own is wider than the room.
func (m *Model) lineText(l Line, n, room int) string {
	t := m.theme
	base := lipgloss.NewStyle().Background(t.Surface)
	var parts []string
	if l.Doing != "" {
		parts = append(parts, l.Doing)
	}
	parts = append(parts, l.Facts[:n]...)
	if len(parts) == 0 || lineWidth(l, n) > room {
		return ""
	}
	sep := base.Foreground(t.Steel).Render(strings.TrimSpace(lineSep))
	return base.Render(" ") + strings.Join(parts, base.Render(" ")+sep+base.Render(" ")) + base.Render(" ")
}

// footerKey lists the inputs for a card footer.
type footerKey struct {
	look        uint64
	left, right string
	room        int
}

// laidFooter caches the last footer layout for a card: the widths for its two parts, and the row that each part draws on the frame surface.
type laidFooter struct {
	lw, rw      int
	left, right strip[footerKey]
}

// layFooter fits the two parts of a footer into the room, each whole or left out, the left part first, and draws each with a surface
// blank at either end. Every cell its text leaves without a background is given the surface, so the part blends with the frame.
func (m *Model) layFooter(c *laidFooter, key footerKey) {
	t := m.theme
	left, right := key.left, key.right
	if ansi.StringWidth(left) > key.room {
		left = ""
	}
	c.lw = ansi.StringWidth(left)
	if ansi.StringWidth(right) > key.room-c.lw {
		right = ""
	}
	c.rw = ansi.StringWidth(right)
	pad := lipgloss.NewStyle().Background(t.Surface).Render(" ")
	surfaced := func(s *strip[footerKey], text string) {
		s.set(m, key, text, ansi.StringWidth(text))
		for i := range s.cells {
			if cell := &s.cells[i]; cell.Width > 0 && cell.Style.Bg == nil {
				cell.Style.Bg = t.Surface
			}
		}
	}
	surfaced(&c.left, pad+left+pad)
	surfaced(&c.right, pad+right+pad)
}

// sideOf returns the frame edge for the clockwise perimeter index k.
func sideOf(k, w, h int) region {
	switch {
	case k < w:
		return rTitle
	case k < w+h-2:
		return rRight
	case k < 2*w+h-2:
		return rBottom
	}
	return rLeft
}
