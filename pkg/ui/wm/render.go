package wm

import (
	"cmp"
	"image/color"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

const (
	minContentW = 4
	minContentH = 3
	minTitleW   = 8
)

// Each piece painted on a frame's edge, such as the title, the close mark and the buttons, has one blank cell at each end. edgeLead is
// the number of cells an edge keeps before its first piece and after its last piece: the corner and one line cell. edgeGap is the least
// number of line cells between two pieces.
const (
	edgeLead = 2
	edgeGap  = 1
)

// inset returns the blank columns and rows between a frame's border and its content. An axis drops its inset only where the frame is too
// small to show its least content otherwise: minContentW by minContentH, or the content a dialog, a floating window or the palette's
// sheet was sized for when that is smaller.
func (m *Model) inset(e *entry, w, h int) (px, py int) {
	leastW, leastH := minContentW, minContentH
	if e != nil && e.fit.W > 0 {
		leastW = min(leastW, e.fit.W)
	}
	if e != nil && e.fit.H > 0 {
		leastH = min(leastH, e.fit.H)
	}
	return m.pads(w, h, leastW, leastH)
}

// pads returns the inset for a frame w by h with content that needs at least leastW by leastH: the standard inset on each axis with
// enough room, and no inset on an axis without it.
func (m *Model) pads(w, h, leastW, leastH int) (px, py int) {
	px, py = m.insetX(), space.InsetY
	if w-2-2*px < leastW {
		px = 0
	}
	if h-2-2*py < leastH {
		py = 0
	}
	return px, py
}

// contentRect returns the box inside the entry's frame f, its border and its inset, in the coordinates f is given in.
func (m *Model) contentRect(e *entry, f Box) Box {
	px, py := m.inset(e, f.W, f.H)
	return Box{f.X + 1 + px, f.Y + 1 + py, f.W - 2 - 2*px, f.H - 2 - 2*py}
}

// Composites the bar, the stage, the veil, the overlay and the toasts into a full screen view with mouse tracking. Handed the screen as
// last drawn while the message before it changed nothing that shows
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
	if veil := stepped(m.veil.Pos, fadeSteps); veil > 0 {
		m.paintBackdrop(veil)
		m.veiled = veil
	}
	if m.parting != nil {
		m.paintBody(m.parting, 0, false, 0)
	}
	if m.overlay != nil {
		m.placeOverlay()
		m.paintBody(m.overlay, 0, true, 0)
	}
	m.paintToasts()
	m.paintLeader()
	m.paintSelection(buf)
	// A window whose language is written right to left shows the frame laid out from the right edge
	if m.mirrored() {
		m.layRightToLeft(buf)
	}
	v := tea.NewView(m.text(buf))
	v.AltScreen = true
	v.MouseMode = m.mouse
	v.BackgroundColor = m.theme.Bg
	v.WindowTitle = m.title
	// The cursor stays out of sight while the keys after the leader wait, as no key reaches what it stands in
	if !m.leader.on {
		v.Cursor = m.cursor()
	}
	if v.Cursor != nil && m.mirrored() {
		v.Cursor.X = m.screenColumn(v.Cursor.X, v.Cursor.Y)
	}
	v.ReportFocus = true
	v.KeyboardEnhancements.ReportEventTypes = true
	v.ProgramStatus = m.status
	m.view, m.viewed = v, true
	return v
}

// Cells of the frame as last composed, laid out as the screen shows them, and the count of the frames composed so far, which moves each
// time the cells may have changed: the kit finds the pictures the terminal places by position in them
func (m *Model) Composed() ([]uv.Line, uint64) {
	if m.buf.Buffer == nil {
		return nil, m.composed
	}
	return m.buf.Lines, m.composed
}

// Shades a fade is drawn in: the veil, a card coming into view or leaving it, the light of focus and of the pointer on a ring and the share
// of an urgency it glows with. Each shade is a step of an eighth, finer than a terminal shows apart over the quarter second a fade takes,
// so a fade over the whole screen draws it a handful of times instead of on every frame, and its tail draws nothing at all
const fadeSteps = 8.0

// Share rounded to the nearest of the steps of a unit it is drawn in
func stepped(v, steps float64) float64 { return math.Round(v*steps) / steps }

// Rows of the screen as last turned into text: the cells of each row with its text, so a row whose cells did not change keeps its text, and
// the text of the whole screen, kept while no row changed so a frame that changed nothing hands the terminal the text it already has
type printed struct {
	cells   []uv.Line
	text    []string
	ok      []bool
	content string
	whole   bool
}

// Text of the composed screen, the way rendering every row of it gives it, each row rendered again only when one of its cells changed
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

// One row of cells a styled string draws, kept while the key it was drawn for stays the same, so chrome that did not change is neither
// styled nor read back into cells again
type strip[K comparable] struct {
	key   K
	ok    bool
	width int
	cells []uv.Cell
}

// Strip of the text build makes for the key, as wide as the text, made again only when the key differs from the one it was made for
func (s *strip[K]) of(m *Model, key K, build func() string) *strip[K] {
	if !s.stale(key) {
		return s
	}
	text := build()
	s.set(m, key, text, ansi.StringWidth(text))
	return s
}

// Reports whether the strip was made for another key than this one, or not yet
func (s *strip[K]) stale(key K) bool { return !s.ok || s.key != key }

// Draws the text into the strip for the key over width columns, the text cut where it runs past them
func (s *strip[K]) set(m *Model, key K, text string, width int) {
	s.key, s.ok, s.width = key, true, max(width, 0)
	if m.row.Buffer == nil || m.row.Width() < s.width {
		m.row = screen{uv.NewBuffer(max(s.width, 64), 1)}
	}
	uv.NewStyledString(text).Draw(m.row, uv.Rect(0, 0, s.width, 1))
	s.cells = append(s.cells[:0], m.row.Lines[0][:s.width]...)
}

// Lays the strip onto the buffer from column x of row y the way drawing its text there does: the columns it covers cleared, then its cells
func (s *strip[K]) draw(buf screen, x, y int) {
	for i := 0; i < s.width; i++ {
		buf.SetCell(x+i, y, nil)
	}
	for i := range s.cells {
		if c := &s.cells[i]; !c.IsZero() {
			buf.SetCell(x+i, y, c)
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
	// A picture fading names no image by its colors any more: it shows as the blank it fades from, and what the terminal placed over it goes
	if gfx.Pictured(&c) {
		c = uv.Cell{Content: " ", Width: 1, Style: uv.Style{Bg: c.Style.Bg}}
	}
	t := m.theme
	old := m.buf.CellAt(x, y)
	oldBg, oldFg, keep := color.Color(t.Bg), color.Color(t.Text), false
	if old != nil {
		oldBg, oldFg = cmp.Or(old.Style.Bg, t.Bg), cmp.Or(old.Style.Fg, t.Text)
		keep = old.Width > 0 && old.Content != " " && old.Content != "" && !gfx.Pictured(old)
	}
	bg := theme.Mix(oldBg, cmp.Or(c.Style.Bg, t.Bg), alpha)
	if c.Content == " " || c.Content == "" {
		if keep {
			out := *old
			out.Style.Bg, out.Style.Fg = bg, theme.Mix(oldFg, bg, alpha)
			m.buf.SetCell(x, y, &out)
			return
		}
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

// Lays the composed face of a card onto the stage at its frame, every cell blended once by its alpha. A picture drawn in cells takes the
// fade of the card a band of its rows at a time, so the fade writes each cell of the picture once: a picture of the card is an empty cell
// of the surface until its band shows and as it is at rest from then on, and a picture the card comes in over shows whole until the band
// over it does, then is gone at once, the card fading in there over the surface alone
func (m *Model) stamp(face screen, p placed) {
	if p.alpha >= 1 || m.theme.Plain {
		face.Draw(m.buf, uv.Rect(p.x, p.y, p.w, p.h))
		return
	}
	t := m.theme
	shown := int(math.Round((1 - p.fade) * fadeSteps))
	own := func(c *uv.Cell) bool { return c.Style.Bg != nil && c.Style.Bg != t.Surface }
	// What a cell of a card under this one holds where it holds nothing, as dark as the veil over it makes it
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
			if c == nil || c.Width == 0 {
				x++
				continue
			}
			if sx := p.x + x; sx >= 0 && sx < len(under) && under[sx] {
				if shown < m.band(p.y+y) {
					x += c.Width
					continue
				}
				m.buf.SetCell(sx, p.y+y, &uv.Cell{Content: " ", Width: 1, Style: uv.Style{Bg: ground}})
			}
			switch {
			case picture == nil || !picture[x]:
				m.ink(p.x+x, p.y+y, *c, p.alpha)
			case shown >= m.band(p.y+y):
				m.ink(p.x+x, p.y+y, *c, 1-p.veil)
			default:
				m.ink(p.x+x, p.y+y, uv.Cell{Content: " ", Width: 1, Style: uv.Style{Bg: t.Surface}}, p.alpha)
			}
			x += c.Width
		}
	}
}

// Whether a cell of the stage that holds no text is filled with a color of its own, neither the surface of a card nor the stage behind them
func (m *Model) filled(c *uv.Cell) bool {
	return c.Style.Bg != nil && c.Style.Bg != m.theme.Surface && c.Style.Bg != m.theme.Bg
}

// Least block elements in a row of cells, with nothing between them but cells filled with a color, that make a picture drawn in cells
const pictureLeast = 4

// Whether a cell holds a block element in a color of its own, as the cells of a picture drawn in cells do
func block(c *uv.Cell) bool {
	if c.Style.Fg == nil || c.Width != 1 {
		return false
	}
	r, size := utf8.DecodeRuneInString(c.Content)
	return size > 0 && size == len(c.Content) && r >= 0x2580 && r <= 0x259f
}

// Which cells of a row belong to a picture drawn in cells, such as a banner or an image laid out in half blocks, nil when none does: from
// the first to the last block element of a run of block elements in colors of their own and of cells filled with a color, when the run
// holds pictureLeast block elements or more. Every cell of a picture has colors of its own, so a fade over one writes all of it again at
// each of its steps, as many bytes as the picture has cells times the few dozen that set two colors. The fades take a picture a band of
// its rows at a time instead, which writes each of its cells once. Filled tells a cell that is empty but for a color behind it, and the
// answer is kept in marks, good until marks is handed over again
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

// Step of a fade, from 1 to the steps a fade is drawn in, at which the row of that many comes into view, into the light or out from under
// the veil, the rows coming in bands from the last one up. A fade the other way lets go of the rows from the first one down
func bandOf(row, rows int) int {
	if rows < 1 {
		return 1
	}
	return 1 + min(max(rows-1-row, 0), rows-1)*int(fadeSteps)/rows
}

// Step of a fade at which a picture drawn in cells takes it in the row of the screen. Every fade goes by the rows of the screen, whatever
// card the picture is on and wherever that card is on its way to, so fades that run together, as the light of a card that comes into view
// or the dim of one a veil comes over, change a cell of a picture in the same frame, and a card still moving to its place takes the
// rows in the same order from frame to frame
func (m *Model) band(row int) int { return bandOf(row, m.height) }

// Draws the tiles, the zoomed and carried tiles over them, then the floats, all shifted by dx
func (m *Model) paintWorkspace(ws *Workspace, dx int, shown bool) {
	if dx <= -m.width || dx >= m.width {
		return
	}
	// The slide fades by the whole cells it has left to go, so a frame of its tail that moves it by no cell draws nothing new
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
			m.paintBody(e, dx, shown, veil)
		}
	}
	if top != nil {
		m.paintBody(top, dx, shown, veil)
	}
	if held != nil {
		m.paintGhost(held, dx)
		m.paintBody(held, dx, shown, veil)
	}
	for _, e := range ws.floats {
		m.paintBody(e, dx, shown, veil)
	}
}

// Block in the middle of a stage holding no cards: a dim line saying so, then a row for every bound hint action, its key and what it does
func (m *Model) paintEmpty(dx int, veil float64) {
	c := &m.emptied
	key := emptyKey{look: m.look, keys: m.keys.Version(), lang: lang.Version(), veil: veil}
	if c.head.stale(key) || !slices.Equal(c.ids, m.empty) {
		m.layEmpty(c, key)
		c.ids = append(c.ids[:0], m.empty...)
	}
	h := 1
	if len(c.offers) > 0 {
		h += 1 + len(c.offers)
	}
	st := m.stage()
	if st.W < c.w+2 || st.H < h {
		return
	}
	x, y := st.X+(st.W-c.w)/2+dx, st.Y+(st.H-h)/2+barHeight
	c.head.draw(m.buf, x, y)
	for i := range c.offers {
		c.offers[i].draw(m.buf, x, y+2+i)
	}
}

// What the block of an empty stage is drawn from besides the actions it offers: the theme, the keys and the language its words come from,
// and how far a slide fades it
type emptyKey struct {
	look, keys, lang uint64
	veil             float64
}

// Block of an empty stage as last laid out: the actions it was laid out for, its widest row, the line saying nothing is open and a row for
// every offer
type laidEmpty struct {
	ids    []string
	w      int
	head   strip[emptyKey]
	offers []strip[emptyKey]
}

// Lays the block of an empty stage out for the key: a row for every bound action, its key and what it does in two columns
func (m *Model) layEmpty(c *laidEmpty, key emptyKey) {
	t := m.theme
	type offer struct{ key, label string }
	var offers []offer
	keyW, labelW := 0, 0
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
		offers = append(offers, offer{key: k, label: label})
		keyW, labelW = max(keyW, ansi.StringWidth(k)), max(labelW, ansi.StringWidth(label))
	}
	head := lang.T("Nothing is open.")
	c.w = ansi.StringWidth(head)
	if len(offers) > 0 {
		c.w = max(c.w, keyW+2+labelW)
	}
	fade := func(fg color.Color) lipgloss.Style {
		return lipgloss.NewStyle().Background(t.Bg).Foreground(theme.Mix(fg, t.Bg, key.veil))
	}
	text := fade(t.TextDim).Render(head)
	c.head.set(m, key, text, ansi.StringWidth(text))
	c.offers = slices.Grow(c.offers[:0], len(offers))[:len(offers)]
	for i, o := range offers {
		text := fade(t.Accent).Render(o.key+strings.Repeat(" ", keyW-ansi.StringWidth(o.key)+2)) + fade(t.Text).Render(o.label)
		c.offers[i].set(m, key, text, ansi.StringWidth(text))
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

// Writes one cell over every stage cell of a box
func (m *Model) fillBox(b Box, c uv.Cell) {
	for y := max(b.Y, barHeight); y < min(b.Y+b.H, m.height); y++ {
		for x := max(b.X, 0); x < min(b.X+b.W, m.width); x++ {
			m.buf.SetCell(x, y, &c)
		}
	}
}

// Screen frame of a card this frame with how lit its ring is, its hover and its opacity
type placed struct {
	x, y, w, h int
	lit, hover float64
	alpha      float64
	// Share of the card a fade of its own takes away, as it comes into view or leaves it, of the alpha it leaves, and the share the slide
	// of its workspace takes away
	fade, veil float64
}

// Places a card on screen for this frame, false when nothing of it would show
func (m *Model) place(e *entry, dx int, shown bool, veil float64) (placed, bool) {
	x, y, w, h := e.rect.Cells()
	x += dx + int(math.Round(e.shake.Pos))
	y += barHeight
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

// Composes a card as a surface with ring, content and edge text, a glyph chip when too small
func (m *Model) paintBody(e *entry, dx int, shown bool, veil float64) {
	p, ok := m.place(e, dx, shown, veil)
	if !ok {
		return
	}
	w, h := p.w, p.h
	face := m.face(w, h)
	if w < 3 || h < 3 {
		m.paintGlyph(face, e, 0, 0, w, h, p.lit)
		m.stamp(face, p)
		return
	}
	m.paintRing(face, e, p)
	f := Box{0, 0, w, h}
	c := m.contentRect(e, f)
	if c.W < minContentW {
		m.paintGlyph(face, e, 1, 1, w-2, h-2, p.lit)
		m.stamp(face, p)
		return
	}
	if o, ok := e.card.(Positioned); ok {
		o.Origin(p.x+c.X, p.y+c.Y)
	}
	m.keepOrder(e, p.x+c.X, p.y+c.Y, c.W, c.H)
	m.content(e, c.W, c.H, (1-p.lit)*contentDim, p.y+c.Y).Draw(face, uv.Rect(c.X, c.Y, c.W, c.H))
	// The pieces of the top edge: the title from the left, then the line or the status ending at end, then the close mark
	end := w - edgeLead
	_, palette := e.card.(*Palette)
	if closable(e.card) && closeFits(w) && (e.ws != nil || e == m.overlay && !palette) {
		end -= closeW + 2 + edgeGap
		m.paintClose(face, f, m.hover == e && m.hoverEdge == rClose, p.lit)
	}
	title := e.card.Title()
	avail := end - edgeLead
	if l, ok := lineOf(e.card); ok {
		avail = m.paintLine(face, e, l, title, avail, end, p.x, p.lit)
	} else {
		e.lineX0, e.lineX1, e.lineAction = 0, 0, ""
		// The status leaves the title its room and the line kept between them, a frame with no title leaving none
		kept := 0
		if title != "" {
			kept = max(e.chrome.named(m, title), minTitleW) + edgeGap
		}
		if sw := m.paintStatus(face, e, end, avail-kept, p.lit); sw > 0 {
			avail -= sw + edgeGap
		}
	}
	m.paintTitle(face, e, title, avail, p.lit)
	focused := e.ws == nil || (shown && e.ws.focus == e && m.overlay == nil)
	if line, own := footerLine(e.card, footerRoom(w)); own && !e.closing {
		m.paintFooter(face, e, line, p.x, w, h)
	} else if focused && !e.closing {
		m.paintHints(face, e, 0, h-1, p.x, w)
	}
	if !e.closing {
		m.paintSheet(face, e, c, p.x, p.y, p.lit, focused)
	}
	m.stamp(face, p)
}

// What the ring of a card is drawn from: the theme, the size, how lit by focus and by the pointer it is, the turn of its gradient, the head
// of the cascade or -1, the urgency it glows with and the share of it lit now, and the edge a pointer grips with the perimeter index of the
// pointer on it or -1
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

// Colors of the ring of a card as last drawn, clockwise from its top left corner, and what they were drawn from
type ringCells struct {
	key    ringKey
	ok     bool
	colors []color.Color
}

// Draws the ring line through the border cells of a face over its surface, its colors mixed again only when what they are drawn from moved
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

// Content cells of a card at the given size and dim, rebuilt only when the card, size, or dim changed. A view whose lines changed only in
// part, such as a transcript growing at its end or a spinner turning, is drawn and tinted again only in the rows whose lines changed
func (m *Model) content(e *entry, w, h int, dim float64, top int) *uv.Buffer {
	// A picture takes a dim by the rows of the screen, so content dimmed part of the way that moved to other rows is dimmed again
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
		view := e.card.View(w, h)
		if fresh || resized || view != e.view {
			if fresh || resized || !m.redraw(e, view, w, h) {
				e.raw.Clear()
				uv.NewStyledString(view).Draw(e.raw, e.raw.Bounds())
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

// Whether a line drawn into a row draws the same cells on its own as within its view, found out the first time it is asked
const (
	unread int8 = iota
	alone
	leaning
)

// Remembers the lines of a view just drawn whole, so the next view can be drawn again only where its lines differ. Whether each draws the
// same on its own is read only once a later view asks, and kept for a line that stayed the same, since it is the line's own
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
			// The same line, kept as a piece of this view so the views before it are let go of
			e.drawn[y] = line
		}
	}
	e.drawn, e.clean = e.drawn[:h], e.clean[:h]
}

// Draws again only the rows of the content whose lines differ from those drawn, reporting false, having drawn nothing, when the view cannot
// be drawn by its rows alone: rows not drawn at this size, or a line that leans on the one before it or leaves a style, a link or a riding
// sequence open for the one after
func (m *Model) redraw(e *entry, view string, w, h int) bool {
	if len(e.drawn) != h || len(e.clean) != h {
		return false
	}
	m.lines = m.lines[:0]
	// The lines are pieces of the view, let go of once it is drawn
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
			// Kept as a piece of this view, so the views before it are let go of
			e.drawn[y] = line
			continue
		}
		uv.NewStyledString(line).Draw(e.raw, uv.Rect(0, y, w, 1))
		e.drawn[y], e.clean[y] = line, alone
		e.redrawn = append(e.redrawn, y)
	}
	return true
}

// Reports whether a line of a view draws the same cells on its own as it does within the whole view: it starts with no mark of no width
// that would join the last cell of the line before, and leaves no sequence unfinished and no style, link or riding sequence open for the
// line after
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

// Address under a content cell of the card, the hyperlink painted there or else a web or file address written out in the text around it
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

// Character of a cell when it can be part of an address written out in text, false for a wide, blank or delimiting one
func (e *entry) linkChar(x, y int) (byte, bool) {
	c := e.raw.CellAt(x, y)
	if c == nil || c.Width != 1 || len(c.Content) != 1 {
		return 0, false
	}
	ch := c.Content[0]
	return ch, ch >= 0x21 && ch <= 0x7e && !strings.ContainsRune(linkBoundary, rune(ch))
}

// Web or file address the text of a row spells out around a cell, without the punctuation of the sentence it ends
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

// Bracket that opens what each closing bracket ends, a closing one with none before it not part of an address
var linkOpeners = map[byte]byte{')': '(', ']': '[', '}': '{'}

// Reports whether a card keeps its last drawing clipped to its frame while its size moves or the screen just resized
func (m *Model) holding(e *entry) bool {
	return m.settling() || m.motion > 0 && !(e.rect.W.Settled() && e.rect.H.Settled())
}

// Gives the content rows from one up to another the surface background and fades them toward the surface by dim, keeping links and the
// cells of pictures intact. A picture drawn in cells takes the dim a band of its rows at a time, each cell of it whole once its band has
// it and not at all until then, so a card that dims or lights up writes each cell of the picture once. Top is the row of the screen the
// first row of the content is drawn in
func (m *Model) tint(s screen, dim float64, from, to, top int) {
	t := m.theme
	// The fade of each color is kept from frame to frame for the dim it was made at, a row drawn again costing a lookup a cell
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
	// How far the card is lit, in the steps a fade is drawn in: at neither end of it, a picture is lit by its rows, from the last one up as
	// the light comes, as it comes into view with its card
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

// Writes the card's glyph in the middle of a box of the face too small for content
func (m *Model) paintGlyph(face screen, e *entry, x, y, w, h int, lit float64) {
	if w < 1 || h < 1 {
		return
	}
	fg := theme.Mix(m.theme.TextDim, m.theme.Accent, math.Max(lit, 0.35))
	m.put(face, x+w/2, y+h/2, glyphOf(e.card, m.theme), uv.Style{Fg: fg, Bg: m.theme.Surface})
}

// What the title of a card is drawn from
type titleKey struct {
	look         uint64
	title        string
	avail        int
	lit, decode  float64
	notch, grips bool
}

// Columns the title takes in the top edge with the notch and a blank either side, measured once for each title and theme
func (c *chrome) named(m *Model, title string) int {
	if !c.measured || c.measuredTitle != title || c.measuredLook != m.look {
		c.measured, c.measuredTitle, c.measuredLook = true, title, m.look
		c.titleWidth = ansi.StringWidth(" " + m.theme.Glyphs.Notch + " " + title + " ")
	}
	return c.titleWidth
}

// Drawings of the edges of a card kept between frames: its ring, its title and the width it takes, its status trailer, its buttons, its
// footer, and the label and arming line of the sheet in view in it
type chrome struct {
	ring          ringCells
	title         strip[titleKey]
	measured      bool
	measuredTitle string
	measuredLook  uint64
	titleWidth    int
	status        strip[statusKey]
	line          laidLine
	hints         laidHints
	footer        laidFooter
	sheet         strip[sheetKey]
	arming        strip[armingKey]
}

// Writes the notch and the title into the top edge of the face within avail columns, the title brightening calmly as the card comes into view
func (m *Model) paintTitle(face screen, e *entry, title string, avail int, lit float64) {
	if avail < minTitleW || title == "" {
		return
	}
	// The notch marks the card that takes the keys, so focus shows even where colors do not
	key := titleKey{look: m.look, title: title, avail: avail, lit: lit, decode: e.decode, notch: lit > 0.5,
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
		if ansi.StringWidth(label) > avail {
			label = ansi.Truncate(label, avail-1, ellipsis) + base.Render(" ")
		}
		return label
	}).draw(face, edgeLead, 0)
}

// What the status trailer of a card is drawn from
type statusKey struct {
	look  uint64
	text  string
	limit int
	lit   float64
}

// paintStatus writes the status trailer into the top edge, ending at column end, if it fits within limit, and returns its width
// including its blanks.
func (m *Model) paintStatus(face screen, e *entry, end, limit int, lit float64) int {
	s, ok := e.card.(Statuser)
	if !ok {
		return 0
	}
	text := strings.TrimSpace(s.Status())
	if text == "" {
		return 0
	}
	// A trailer too wide for a limit too narrow to cut it into is left out, drawn as nothing
	st := e.chrome.status.of(m, statusKey{look: m.look, text: text, limit: limit, lit: lit}, func() string {
		t := m.theme
		if tw := ansi.StringWidth(text); tw+2 > limit {
			if limit < minTitleW {
				return ""
			}
			text = ellipsis + ansi.TruncateLeft(text, tw-(limit-2-len(ellipsis)), "")
		}
		return lipgloss.NewStyle().Background(t.Surface).Foreground(theme.Mix(t.TextDim, t.Ice, lit)).Render(" " + text + " ")
	})
	if st.width == 0 {
		return 0
	}
	st.draw(face, end-st.width, 0)
	return st.width
}

// Inverts the cells under the current text sweep
func (m *Model) paintSelection(buf screen) {
	s := m.sel
	if s == nil || !s.moved {
		return
	}
	r := m.contentRect(s.e, s.e.frame())
	// The card's sheet and its margin cover part of the content under the sweep
	sheet, covered := m.sheetAt(s.e)
	t := m.theme
	for y := 0; y < r.H; y++ {
		for x := 0; x < r.W; x++ {
			if !s.covers(x, y) || covered && sheet.cover.contains(r.X+x, r.Y+y) {
				continue
			}
			c := buf.CellAt(r.X+x, r.Y+y+barHeight)
			if c == nil {
				continue
			}
			c.Style.Bg = t.Ice
			c.Style.Fg = t.Bg
		}
	}
}

// Darkens every cell but the field a palette types into by the veil share so the overlay stands out. A picture drawn in cells goes under
// the veil a band of its rows at a time, each cell of it as dark as the whole veil makes it once its band is under and as it is until
// then, so the veil coming or going writes each cell of the picture once
func (m *Model) paintBackdrop(amount float64) {
	if m.theme.Plain {
		return
	}
	t := m.theme
	// The shade of each color is kept from frame to frame for each step of the veil, a backdrop that does not move costing a lookup a cell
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
	// How far the veil is off, in the steps a fade is drawn in: at neither end of it, a picture is under it by its rows, coming out from
	// the last one up as the veil leaves, as it comes into view with its card
	clear := int(fadeSteps) - int(math.Round(amount*fadeSteps))
	var whole func(color.Color) color.Color
	if clear > 0 {
		whole = shader(backdropDim)
	}
	fx, fw := m.fieldBox()
	open := m.docked() != nil
	for y := 0; y < m.height; y++ {
		var picture []bool
		if whole != nil && y < len(m.buf.Lines) {
			picture = pictured(m.buf.Lines[y], m.filled, &m.marks)
		}
		for x := 0; x < m.width; x++ {
			field := open && y < barHeight && x >= fx-1 && x <= fx+fw
			if field && x >= fx && x < fx+fw {
				continue
			}
			c := m.buf.CellAt(x, y)
			if c == nil || c.Width == 0 {
				continue
			}
			// A picture under the veil names no image by its colors any more: it is the blank it lies on, and what the terminal placed over
			// it goes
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

// Draws toasts stacked under the bar at the right, sliding and fading in and out at the edge. A toast says its whole sentence: one wider
// than half the screen goes on in the rows under its first
func (m *Model) paintToasts() {
	if len(m.toasts) == 0 || m.width < 12 {
		return
	}
	y := barHeight
	for _, tt := range m.toasts {
		if y >= m.height {
			break
		}
		d := m.toastRows(tt)
		lw, n := d.lw, len(d.lines)
		slide := min(max(tt.x.Pos, 0), 1)
		x := m.width - m.edgeX() - lw + int(math.Round(tt.x.Pos*float64(lw+m.edgeX())))
		alpha := 1 - slide
		face := m.face(lw, n)
		for row := range d.rows {
			m.pad(x-1, y+row, lw+2, alpha)
			d.rows[row].draw(face, 0, row)
		}
		m.stamp(face, placed{x: x, y: y, w: lw, h: n, alpha: alpha})
		y += n + toastGap - 1
	}
}

// What the rows of a toast are drawn from besides its own text and level: the theme and the width of the screen it wraps to
type toastKey struct {
	look  uint64
	width int
}

// Rows of a toast as last drawn: its text wrapped, the columns it takes with its mark and edges, and the row each line draws
type toastLook struct {
	lines []string
	lw    int
	rows  []strip[toastKey]
}

// Rows of the toast at the width of the screen, wrapped and styled once for each theme and width: its mark leading the first, the rest
// set in under it
func (m *Model) toastRows(tt *toast) *toastLook {
	key := toastKey{look: m.look, width: m.width}
	d := &tt.drawn
	if len(d.rows) > 0 && !d.rows[0].stale(key) {
		return d
	}
	t := m.theme
	base := lipgloss.NewStyle().Background(t.Surface)
	glyph, fg := levelLook(tt.level, t)
	d.lines = m.toastLines(tt.text)
	width := 0
	for _, line := range d.lines {
		width = max(width, ansi.StringWidth(line))
	}
	mark := ansi.StringWidth(glyph) + 1
	d.lw = 1 + mark + width + 1
	d.rows = slices.Grow(d.rows[:0], len(d.lines))[:len(d.lines)]
	for row, line := range d.lines {
		lead := base.Render(strings.Repeat(" ", mark))
		if row == 0 {
			lead = base.Foreground(fg).Bold(true).Render(glyph) + base.Render(" ")
		}
		label := base.Render(" ") + lead + base.Foreground(t.Text).Render(line) + base.Render(strings.Repeat(" ", width-ansi.StringWidth(line)+1))
		d.rows[row].set(m, key, label, d.lw)
	}
	return d
}

// Mark and color of a level, as the toasts and the readout show it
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

// Text of a toast in the rows it takes, none wider than half the screen less its mark and edges
func (m *Model) toastLines(text string) []string {
	return strings.Split(ansi.Wordwrap(text, max(10, m.width/2)-4, ""), "\n")
}

// Pads a one row surface with a blank surface cell at each end
func (m *Model) pad(x, y, w int, alpha float64) {
	for _, cx := range []int{x, x + w - 1} {
		if cx < 0 || cx >= m.width || y < barHeight || y >= m.height {
			continue
		}
		m.ink(cx, y, uv.Cell{Content: " ", Width: 1, Style: uv.Style{Bg: m.theme.Surface}}, alpha)
	}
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

// Border colors of the ring the key draws into out, clockwise from the top left corner: the gradient lit by focus with corner brackets, an
// urgency pulse, a hovered grip and the cascade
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

// A ring turns one cell at a time up to this many cells around, and a stride of this share of it at a time past that: the colors of a long
// gradient change by less than a shade from one cell to the next, so turning it cell by cell would draw every row the card spans again
// many times a second for a change nobody sees
const flowStride = 64

// Turn of the gradient around a ring of n cells at the flow of the frames now, at the same pace on every ring
func (m *Model) turn(n int) int {
	turn := int(m.phase)
	return turn - turn%max(1, n/flowStride)
}

// Reports whether perimeter index k lies on the top left or bottom right corner bracket of the frame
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

// Most ring lengths whose gradients are kept at once, those of the cards at rest. A card growing into view passes through lengths that are
// let go of together once there are more
const maxRings = 16

// Gradient ring of n colors for a border of that perimeter, kept per length, or the one color of a ring that runs through none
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

// Terminal cursor of the palette input, otherwise of the overlay or focused card in screen space, nil when hidden
func (m *Model) cursor() *tea.Cursor {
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
	r := m.contentRect(e, e.frame())
	if r.W < minContentW || r.H < 1 {
		return nil
	}
	out := *c
	out.X, out.Y = r.X+c.X, r.Y+barHeight+c.Y
	if !r.contains(out.X, out.Y-barHeight) {
		return nil
	}
	if s, on := m.sheetAt(e); on && e != m.overlay && s.cover.contains(out.X, out.Y-barHeight) {
		return nil
	}
	return &out
}

// Most graphemes whose measured cells are kept, those of the chrome and of the words on the bar. Text that runs through more lets them go
// together
const maxGlyphs = 4096

// Writes one styled grapheme, reusing the measured cell for that grapheme
func (m *Model) put(buf screen, x, y int, s string, st uv.Style) {
	if x < 0 || y < 0 {
		return
	}
	c, ok := m.glyphs[s]
	if !ok {
		// Kept apart from the text it was cut from, which the kept cell would otherwise hold on to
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

// Colors one change of color made at each strength it was asked at, such as a fade toward the surface by a dim, kept from frame to frame
// while the theme stays and let go of together once they number more than maxShades
type shadeCache struct {
	look uint64
	size int
	by   map[float64]map[color.Color]color.Color
}

// Colors made at the strength under the theme, which the caller adds to and counts in size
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

// Paints the buttons of the card into its bottom edge and records the columns each covers. The one enter presses is lit, and each names its
// key after its label. In an edge too narrow for every button the first, which enter presses, and the last, the way out, stay while the
// buttons between them go from the right. A button never shows without its key. When even one label is too wide the row slides to keep
// the lit one in view, an arrow on each side that has more
func (m *Model) paintHints(face screen, e *entry, x0, y, sx, w int) {
	hints := hintsOf(e.card)
	key := hintsKey{look: m.look, keys: m.keys.Version(), lang: lang.Version(), w: w, button: e.button, first: e.first, hovered: m.hover == e}
	if key.hovered {
		key.hot = m.hintHot
	}
	c := &e.chrome.hints
	if c.row.stale(key) || !slices.Equal(c.from, hints) {
		m.layHints(c, hints, key)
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

// What the buttons along the bottom edge of a card are drawn from besides the hints themselves: the theme, the keys and the language their
// words come from, the width, the button in hand and the first in view, and the one under the pointer
type hintsKey struct {
	look, keys, lang uint64
	w, button, first int
	hovered          bool
	hot              string
}

// Buttons of a card as last laid out: the hints they were laid out for, the row they draw, the actions in order, the button in hand and
// the first in view, and the columns each covers counted from the left edge of the frame
type laidHints struct {
	from          []Hint
	row           strip[hintsKey]
	buttons       []string
	button, first int
	spans         []hintSpan
}

// Lays the buttons of the hints out for the key: which show at the width, the one in hand and the row they draw
func (m *Model) layHints(c *laidHints, hints []Hint, key hintsKey) {
	c.buttons, c.spans, c.button, c.first = c.buttons[:0], c.spans[:0], key.button, key.first
	var labels, chords []string
	for _, h := range hints {
		if label := m.buttonLabel(h); label != "" {
			labels = append(labels, label)
			chords = append(chords, m.keys.Reach(h.Action))
			c.buttons = append(c.buttons, h.Action)
		}
	}
	// The buttons share the edge less its corners and the blank at either end of the row
	room := key.w - 2*edgeLead - 2
	if len(labels) == 0 || room < minTitleW {
		c.buttons = c.buttons[:0]
		c.row.set(m, key, "", 0)
		return
	}
	if c.button >= len(labels) {
		c.button = 0
	}
	// Cells a button takes: its label and its key, if it has one, with a space at either end
	span := func(i int) int {
		width := ansi.StringWidth(labels[i]) + 2
		if chords[i] != "" {
			width += ansi.StringWidth(chords[i]) + 1
		}
		return width
	}
	keyed := 0
	for i := range labels {
		keyed += span(i)
	}
	// Too narrow for every button: the buttons between the first and the last go from the right until the row fits, the one in hand
	// moving with what stays
	if n := len(labels); keyed > room {
		at := c.button
		for i := n - 2; i >= 1 && keyed > room; i-- {
			keyed -= span(i)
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
	for {
		used := 0
		if first > 0 {
			used = 2
		}
		for last = first; last < n; last++ {
			more := 0
			if last+1 < n {
				more = 2
			}
			if width := span(last); used+width+more <= room {
				used += width
			} else if last == first {
				labels[last] = ansi.Truncate(labels[last], max(room-used-more-2, 1), ellipsis)
				last++
				break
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
		c.spans = append(c.spans, hintSpan{x0: col, x1: col + 2, id: buttonAt + strconv.Itoa(to)})
		col += 2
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

// Word on a button, its own or the label of its action, with a capital first letter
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

// Writes the card's own footer, its status, into the bottom edge on the frame surface, one part from the left corner and one up to the
// right corner with the border between them, and records the spans a click fires. A card with a footer names the keys that matter in it
// itself, so no legend is painted over it
func (m *Model) paintFooter(face screen, e *entry, line FooterLine, sx, w, h int) {
	e.hints = e.hints[:0]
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

// Footer of the card, the shown tab's for a tab group. false for a card that paints none
func footerOf(c Card) (Footer, bool) {
	if g, grouped := c.(*Tabs); grouped {
		return footerOf(g.current())
	}
	f, ok := c.(Footer)
	return f, ok
}

// Footer line the card paints into its bottom edge at the room, false for a card with none or with nothing to say there now, whose edge
// keeps the buttons
func footerLine(c Card, room int) (FooterLine, bool) {
	f, ok := footerOf(c)
	if !ok || room < minTitleW {
		return FooterLine{}, false
	}
	line := f.Footer(room)
	return line, line.Left != "" || line.Right != ""
}

// Line of the card's top edge, the shown tab's for a tab group. false for a card with none
func lineOf(c Card) (Line, bool) {
	if g, grouped := c.(*Tabs); grouped {
		return lineOf(g.current())
	}
	if l, ok := c.(Liner); ok {
		return l.Line(), true
	}
	return Line{}, false
}

// What the line of a card's top edge is drawn from
type lineKey struct {
	look         uint64
	doing, facts string
	keep, room   int
	title        int
	lit          float64
}

// Line of a top edge as last fitted: the facts it shows, the columns it leaves the title, whether its doing text was cut, and its drawing
type laidLine struct {
	shown, title int
	cut          bool
	row          strip[lineKey]
}

// paintLine fits the line into room columns beside the title and draws it ending at column end of the face: doing first, then the facts
// that fit whole, the least important left out first and the title giving way before the first Keep do, "..." after the line when any is
// left out. It records where a click fires the line's action, and returns the columns the title keeps.
func (m *Model) paintLine(face screen, e *entry, l Line, title string, room, end, sx int, lit float64) int {
	full := e.chrome.named(m, title)
	key := lineKey{look: m.look, doing: l.Doing, facts: strings.Join(l.Facts, "\x00"), keep: l.Keep, room: room, title: full, lit: lit}
	c := &e.chrome.line
	if c.row.stale(key) {
		c.shown, c.title = fitLine(l, full, room)
		var text string
		text, c.cut = m.lineText(l, c.shown, room)
		c.row.set(m, key, text, ansi.StringWidth(text))
	}
	e.lineX0, e.lineX1, e.lineAction = 0, 0, ""
	if c.row.width == 0 {
		return room
	}
	at := end - c.row.width
	c.row.draw(face, at, 0)
	if l.Action != "" && (len(l.Facts) > 0 || c.cut) {
		e.lineX0, e.lineX1, e.lineAction = sx+at, sx+at+c.row.width, l.Action
	}
	return c.title
}

// Separator of the parts of a top edge line, and its mark of facts left out
const (
	lineSep  = " · "
	lineMore = " ..."
)

// ellipsis ends any text the window manager cuts short.
const ellipsis = "..."

// Columns the line takes with n facts shown, a blank either side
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
	if n < len(l.Facts) {
		w += len(lineMore)
	}
	return w
}

// How many facts show whole and the columns the title keeps, 0 for none: the least important facts go first while more than Keep show,
// then the title shrinks and goes, then the rest of the facts
func fitLine(l Line, title, room int) (shown, keep int) {
	fits := func(n, tw int) bool {
		if tw == 0 {
			return lineWidth(l, n) <= room
		}
		return tw+edgeGap+lineWidth(l, n) <= room
	}
	n := len(l.Facts)
	for n > l.Keep && !fits(n, title) {
		n--
	}
	tw := title
	if !fits(n, tw) {
		if tw = room - edgeGap - lineWidth(l, n); tw < minTitleW {
			tw = 0
		}
	}
	for n > 0 && !fits(n, tw) {
		n--
	}
	return n, tw
}

// Text of the line with n facts, and whether the doing text was cut, which happens only when it alone runs past the room
func (m *Model) lineText(l Line, n, room int) (string, bool) {
	t := m.theme
	base := lipgloss.NewStyle().Background(t.Surface)
	var parts []string
	if l.Doing != "" {
		parts = append(parts, l.Doing)
	}
	parts = append(parts, l.Facts[:n]...)
	if len(parts) == 0 {
		return "", false
	}
	sep := base.Foreground(t.Steel).Render(strings.TrimSpace(lineSep))
	text := strings.Join(parts, base.Render(" ")+sep+base.Render(" "))
	if n < len(l.Facts) {
		text += base.Foreground(t.TextDim).Render(lineMore)
	}
	cut := ansi.StringWidth(text)+2 > room
	if cut {
		text = ansi.Truncate(text, max(room-2, 0), ellipsis)
	}
	return base.Render(" ") + text + base.Render(" "), cut
}

// What the footer of a card is drawn from
type footerKey struct {
	look        uint64
	left, right string
	room        int
}

// Footer of a card as last laid out: the columns of its two parts, and the row each draws on the frame surface
type laidFooter struct {
	lw, rw      int
	left, right strip[footerKey]
}

// Cuts the two parts of a footer to the room and draws each with a blank of the surface at either end, every cell its text leaves without
// a background given the surface, so the part reads as one with the frame. The column a wide character covers past its first keeps
// nothing of its own, so the character stays whole
func (m *Model) layFooter(c *laidFooter, key footerKey) {
	t := m.theme
	left := ansi.Truncate(key.left, key.room, "")
	c.lw = ansi.StringWidth(left)
	right := ansi.Truncate(key.right, max(key.room-c.lw, 0), "")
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

// Frame edge a clockwise perimeter index falls on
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
