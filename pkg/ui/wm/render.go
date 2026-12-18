package wm

import (
	"cmp"
	"image/color"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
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
	// minContentW and minContentH are the minimum content dimensions for rendering a full framed card instead of a glyph chip.
	minContentW = 4
	minContentH = 3
	// mainContentW and stackContentW are minimum content widths for side-by-side master and stack columns.
	mainContentW  = 20
	stackContentW = 14
	// minLabelW is the minimum width allocated to a label beside its shortcut on the empty stage.
	minLabelW = 8
	// minTitleW is the minimum width reserved for a top-border title.
	minTitleW = 8
	// frameTitleW is the minimum frame width required to display a title.
	frameTitleW = 2*edgeLead + minTitleW
)

// Frame border pieces include 1-cell side padding; edgeLead accounts for corner plus one border cell, and edgeGap separates pieces.
const (
	edgeLead = 2
	edgeGap  = 1
)

// minContent returns e's minimum content dimensions, clamped to e.fit when smaller.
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

// roomy reports whether a w-by-h frame can display at least minW-by-minH content plus borders, padding, and minTitleW.
func (m *Model) roomy(w, h, minW, minH int) bool {
	return w >= frameTitleW && w-2-2*m.insetX() >= max(minW, 1) && h-2-2*space.InsetY >= max(minH, 1)
}

// shows reports whether e's frame f is large enough to render content instead of a glyph chip.
func (m *Model) shows(e *entry, f Box) bool {
	w, h := minContent(e)
	return m.roomy(f.W, f.H, w, h)
}

// contentRect returns the inner content bounds of frame f inside its border and padding.
func (m *Model) contentRect(f Box) Box {
	px, py := m.insetX(), space.InsetY
	return Box{f.X + 1 + px, f.Y + 1 + py, f.W - 2 - 2*px, f.H - 2 - 2*py}
}

// paintChip centers a card's glyph inside a frame too small for content.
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

// View composites the bar, stage, backdrop, overlay, toasts, tray, and leader sheet, returning the cached view when unchanged.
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
	// Place the overlay before painting selection so selection stays outside the overlay frame.
	if m.overlay != nil {
		m.placeOverlay()
	}
	// Paint selection highlights before backdrop/overlay layers.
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
	// Mirror layout horizontally when an RTL locale is active.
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
	// Hide the terminal cursor while leader mode is active.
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

// Composed returns the composed cell lines and frame counter for direct cell-level rendering.
func (m *Model) Composed() ([]uv.Line, uint64) {
	if m.buf.Buffer == nil {
		return nil, m.composed
	}
	return m.buf.Lines, m.composed
}

// fadeSteps quantizes fade animations into 8 steps to minimize full-screen redraws during transitions.
const fadeSteps = 8.0

// stepped quantizes v to the nearest step out of steps.
func stepped(v, steps float64) float64 { return math.Round(v*steps) / steps }

// printed caches rendered ANSI text per row to skip re-rendering unchanged rows.
type printed struct {
	cells   []uv.Line
	text    []string
	ok      []bool
	content string
	whole   bool
}

// text serializes buf to ANSI text, re-rendering only rows whose cells changed.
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

// strip caches rendered cells for a single styled string keyed by K.
type strip[K comparable] struct {
	key   K
	ok    bool
	width int
	cells []uv.Cell
}

// of returns the cached strip for key, calling build if stale.
func (s *strip[K]) of(m *Model, key K, build func() string) *strip[K] {
	if !s.stale(key) {
		return s
	}
	text := build()
	s.set(m, key, text, ansi.StringWidth(text))
	return s
}

// stale reports whether the strip is unset or keyed differently.
func (s *strip[K]) stale(key K) bool { return !s.ok || s.key != key }

// set renders text into the strip over width columns for key.
func (s *strip[K]) set(m *Model, key K, text string, width int) {
	s.key, s.ok, s.width = key, true, max(width, 0)
	if m.row.Buffer == nil || m.row.Width() < s.width {
		m.row = screen{uv.NewBuffer(max(s.width, 64), 1)}
	}
	drawText(m.row, text, uv.Rect(0, 0, s.width, 1))
	s.cells = append(s.cells[:0], m.row.Lines[0][:s.width]...)
}

// draw copies the strip onto buf at (x, y), preserving underlying background colors on blank cells.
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

// ink blends cell c onto the stage buffer at (x, y) with opacity alpha.
func (m *Model) ink(x, y int, c uv.Cell, alpha float64) {
	if x < 0 || y < barHeight || x >= m.width || y >= m.height {
		return
	}
	if alpha >= 1 || m.theme.Plain {
		m.buf.SetCell(x, y, &c)
		return
	}
	// Fading graphics cells drop image markers and render as solid background blanks.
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

// face returns a Surface-filled scratch buffer at least w by h for composing a card.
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

// stamp composites a card face onto m.buf with alpha blending and row-banded image fades.
func (m *Model) stamp(face screen, p placed) {
	if p.alpha >= 1 || m.theme.Plain {
		face.Draw(m.buf, uv.Rect(p.x, p.y, p.w, p.h))
		return
	}
	t := m.theme
	shown := int(math.Round((1 - p.fade) * fadeSteps))
	own := func(c *uv.Cell) bool { return c.Style.Bg != nil && c.Style.Bg != t.Surface }
	// ground is the underlying card background color, dimmed by any active veil.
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

// filled reports whether a cell has a non-default, non-Surface background color.
func (m *Model) filled(c *uv.Cell) bool {
	return c.Style.Bg != nil && c.Style.Bg != m.theme.Surface && c.Style.Bg != m.theme.Bg
}

// pictureLeast is the minimum block-element count in a row run to treat it as an image band.
const pictureLeast = 4

// block reports whether c is a colored Unicode block-element cell.
func block(c *uv.Cell) bool {
	if c.Style.Fg == nil || c.Width != 1 {
		return false
	}
	r, size := utf8.DecodeRuneInString(c.Content)
	return size > 0 && size == len(c.Content) && r >= 0x2580 && r <= 0x259f
}

// pictured marks block-element image spans in line using marks as scratch storage, returning nil if none meet pictureLeast.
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

// bandOf maps row to a fade step in [1, fadeSteps], revealing bottom-to-top.
func bandOf(row, rows int) int {
	if rows < 1 {
		return 1
	}
	return 1 + min(max(rows-1-row, 0), rows-1)*int(fadeSteps)/rows
}

// band returns the fade step for screen row so overlapping fades update image rows in sync.
func (m *Model) band(row int) int { return bandOf(row, m.height) }

// paintWorkspace renders tiles, zoomed/dragged tiles, floats, or the empty-stage hints shifted by dx.
func (m *Model) paintWorkspace(ws *Workspace, dx int, shown bool) {
	if dx <= -m.width || dx >= m.width {
		return
	}
	// Quantize slide dim to integer-cell movement.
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

// paintEmpty renders the centered empty-stage message and available shortcut hints.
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

// emptyKey is the cache key for the empty-stage placeholder layout.
type emptyKey struct {
	look, keys, lang uint64
	veil             float64
	room             int
}

// laidEmpty caches rendered empty-stage header and hint strips.
type laidEmpty struct {
	ids    []string
	w      int
	head   []strip[emptyKey]
	offers [][]strip[emptyKey]
}

// layEmpty builds wrapped header and shortcut hint rows within key.room columns.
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

// paintGhost renders a faint drop-target preview at a dragged tile's resting box.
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

// fillBox fills stage cells inside b with c.
func (m *Model) fillBox(b Box, c uv.Cell) {
	for y := max(b.Y, barHeight); y < min(b.Y+b.H, m.height); y++ {
		for x := max(b.X, 0); x < min(b.X+b.W, m.width); x++ {
			m.buf.SetCell(x, y, &c)
		}
	}
}

// placed stores screen bounds and quantized animation parameters for rendering a card.
type placed struct {
	x, y, w, h int
	lit, hover float64
	alpha      float64
	// fade is the card's own hide/open fade; veil is the workspace slide dim.
	fade, veil float64
}

// place computes screen bounds and opacity for e, returning false if off-screen or invisible.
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

// paintBody composes a card's border, content, title, status/line, buttons/footer, and attached sheet onto the stage.
func (m *Model) paintBody(e *entry, shown bool, veil float64) {
	p, ok := m.place(e, shown, veil)
	if !ok {
		return
	}
	w, h := p.w, p.h
	face := m.face(w, h)
	f := Box{0, 0, w, h}
	if !m.shows(e, f) {
		// Clear border hit targets when rendering a collapsed glyph chip.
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
	// Top border order: title on left, status/line and close button on right.
	end := w - edgeLead
	forms := titleForms(e.card)
	closing := m.closes(e) && closeShows(w, len(forms) > 0)
	if closing {
		end -= closeW + 2 + edgeGap
	}
	avail := end - edgeLead
	// Notify FactsHolder before rendering content so overflowing facts appear inside the body on the same frame.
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
		// Title takes priority over status; fit the longest title variant first, then status in remaining space.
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
		// Clear button hit spans when not focused.
		e.hints = e.hints[:0]
	}
	if !e.closing {
		m.paintSheet(face, e, c, p.x, p.y, p.lit, focused)
	}
	m.stamp(face, p)
}

// ringKey caches inputs for computing card border cell colors.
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

// ringCells caches computed border colors clockwise from the top-left corner.
type ringCells struct {
	key    ringKey
	ok     bool
	colors []color.Color
}

// paintRing renders the card border using cached gradient, focus, hover, urgency, and cascade colors.
func (m *Model) paintRing(face screen, e *entry, p placed) {
	t := m.theme
	key := ringKey{look: m.look, w: p.w, h: p.h, lit: p.lit, hover: p.hover, head: -1, spot: -1}
	if p.lit > 0 && m.flowing {
		key.turn = m.turn(2*(p.w+p.h) - 4)
	}
	// Render the cascade highlight only on the focused card when supported.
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

// content renders or updates e's content buffer at (w, h) with dim and screen top offset, updating changed lines incrementally.
func (m *Model) content(e *entry, w, h int, dim float64, top int) *uv.Buffer {
	// Re-tint partially dimmed graphics rows when vertical position changes.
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
			e.sweeps(w, h)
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
		e.sweeps(w, h)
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

// sweeps records the runs of text in each of the h content rows of e as just drawn, w cells wide, for a sweep to keep to: what the
// card tells is text, short of the manager's own rail. A card that is all text with no such rail beside it records nothing.
func (e *entry) sweeps(w, h int) {
	card, told := e.card.(Sweepable)
	o := &e.over
	text := w
	if o.on && o.total > o.h {
		text = w - space.Rail
	}
	if !told && text == w {
		e.runs = e.runs[:0]
		return
	}
	for len(e.runs) < h {
		e.runs = append(e.runs, nil)
	}
	e.runs = e.runs[:h]
	for y := range e.runs {
		row := e.runs[y][:0]
		if told {
			row = card.Sweeps(y+o.shift(), row)
		} else {
			row = append(row, Span{0, text})
		}
		e.runs[y] = Cut(Cut(row, text, math.MaxInt), math.MinInt, 0)
	}
}

// textIn returns the runs of text in content row y of e: those recorded as it was last drawn for a row on screen, and one run across
// the row while every cell is text.
func (e *entry) textIn(y int, whole *[1]Span) []Span {
	if y >= 0 && y < len(e.runs) {
		return e.runs[y]
	}
	if len(e.runs) > 0 || e.raw.Buffer == nil {
		return nil
	}
	whole[0] = Span{0, e.raw.Width()}
	return whole[:]
}

// overflow manages manager-level vertical scrolling and scrollbar state when a card view exceeds its content box.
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

// bar builds the Scrollbar state for an overflowing view.
func (o *overflow) bar() render.Scrollbar {
	return o.grip.On(render.Scrollbar{Height: o.h, Total: o.total, Offset: o.top, Visible: o.h})
}

// onRail reports whether content cell (x, y) is on the overflow scrollbar rail.
func (o *overflow) onRail(x, y int) bool {
	return o.on && o.total > o.h && x >= o.w-space.Rail && x < o.w && y >= 0 && y < o.h
}

// shift returns the current vertical scroll offset in rows.
func (o *overflow) shift() int {
	if !o.on {
		return 0
	}
	return o.top
}

// scrollTo clamps and updates the scroll offset, returning true if it changed.
func (o *overflow) scrollTo(top int) bool {
	top = min(max(top, 0), max(o.total-o.h, 0))
	moved := top != o.top
	o.top = top
	return moved
}

// viewOf renders e's view, enabling an overflow scrollbar when row count exceeds h.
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

// overMouse handles scrollbar clicks/drags and wheel events on overflowing views, deferring Wheeler regions to the card.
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

// Line self-containment states for incremental row redraws.
const (
	unread int8 = iota
	alone
	leaning
)

// drewLines records rendered lines from a full redraw for future incremental diffs.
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
			// Replace stored slice reference with the new view string so old view strings can be GC'd.
			e.drawn[y] = line
		}
	}
	e.drawn, e.clean = e.drawn[:h], e.clean[:h]
}

// redraw updates only changed content lines when every unchanged and changed line is self-contained.
func (m *Model) redraw(e *entry, view string, w, h int) bool {
	if len(e.drawn) != h || len(e.clean) != h {
		return false
	}
	m.lines = m.lines[:0]
	// Clear scratch slice after drawing so old view strings are not retained.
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
			// Replace stored slice reference so old view strings can be GC'd.
			e.drawn[y] = line
			continue
		}
		drawText(e.raw, line, uv.Rect(0, y, w, 1))
		e.drawn[y], e.clean[y] = line, alone
		e.redrawn = append(e.redrawn, y)
	}
	return true
}

// selfContained reports whether line renders identically in isolation (no unclosed styles/links or leading combining marks).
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

// drawText renders sanitized styled text into area.
func drawText(buf uv.Screen, text string, area uv.Rectangle) {
	uv.NewStyledString(unhide(text)).Draw(buf, area)
}

// unhide strips standalone CR, C1 controls, bidi overrides, and non-flag TAG characters, preserving valid UTF-8 and flag sequences.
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
			// Drop standalone CR and C1 controls.
		case r == utf8.RuneError && size == 1:
			b.WriteRune(utf8.RuneError)
		default:
			b.WriteString(text[i : i+size])
		}
		i += size
	}
	return term.StripToolMetadata(b.String())
}

// hides fast-scans text for bytes that require sanitization by unhide.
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

// flagLen returns the byte length of an emoji RGI flag tag sequence at the start of text, or 0.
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

// linkAt returns the hyperlink or plain-text URL under content cell (x, y).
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

// linkBoundary lists characters that terminate plain-text URLs.
const linkBoundary = "<>\"'` "

// linkChar returns the ASCII byte at content cell (x, y) if valid in a plain-text URL.
func (e *entry) linkChar(x, y int) (byte, bool) {
	c := e.raw.CellAt(x, y)
	if c == nil || c.Width != 1 || len(c.Content) != 1 {
		return 0, false
	}
	ch := c.Content[0]
	return ch, ch >= 0x21 && ch <= 0x7e && !strings.ContainsRune(linkBoundary, rune(ch))
}

// writtenLinkAt extracts a plain-text http/file URL containing cell (x, y), stripping trailing punctuation.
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
	for _, m := range linkScheme().FindAllStringIndex(token, -1) {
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
		opener, closes := linkOpener(last)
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

// linkScheme matches http://, https://, and file:// URL prefixes, compiled on first use.
var linkScheme = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?:https?|file)://`) })

// linkOpener returns the opener paired with a closing bracket for balanced URL punctuation stripping, or false if c closes nothing.
func linkOpener(c byte) (byte, bool) {
	switch c {
	case ')':
		return '(', true
	case ']':
		return '[', true
	case '}':
		return '{', true
	}
	return 0, false
}

// holding reports whether e should clip its previous render instead of resizing mid-animation or resize.
func (m *Model) holding(e *entry) bool {
	return m.settling() || m.motion > 0 && !(e.rect.W.Settled() && e.rect.H.Settled())
}

// tint applies Surface background backfill and dim shading to content rows [from, to) with banded image dimming.
func (m *Model) tint(s screen, dim float64, from, to, top int) {
	t := m.theme
	// Cache faded colors per dim level across frames.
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
	// Quantize focus brightness into fadeSteps for banded image updates.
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

// titleKey is the cache key for a rendered title segment.
type titleKey struct {
	look         uint64
	title        string
	lit, decode  float64
	notch, grips bool
}

// titleWidth returns the column width of a title segment with notch and padding, or 0 if empty.
func (m *Model) titleWidth(title string) int {
	if title == "" {
		return 0
	}
	return ansi.StringWidth(" " + m.theme.Glyphs.Notch + " " + title + " ")
}

// named computes and caches title segment widths for forms under the current theme.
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

// titleFit selects the longest title variant in forms that fits within avail columns.
func (m *Model) titleFit(e *entry, forms []string, avail int) (string, int) {
	for i, tw := range e.chrome.named(m, forms) {
		if tw > 0 && tw <= avail {
			return forms[i], tw
		}
	}
	return "", 0
}

// chrome caches rendered border elements across frames.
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

// paintTitle renders the title segment with focus notch or drag grip onto face when it fits within avail.
func (m *Model) paintTitle(face screen, e *entry, title string, avail int, lit float64) {
	tw := m.titleWidth(title)
	if i := slices.Index(e.chrome.measuredForms, title); i >= 0 && e.chrome.measuredLook == m.look {
		tw = e.chrome.formWidths[i]
	}
	if tw == 0 || tw > avail {
		return
	}
	// Draw focus notch whenever lit > 0.5 for non-color focus visibility.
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

// statusKey is the cache key for a rendered top-border status trailer.
type statusKey struct {
	look uint64
	text string
	lit  float64
}

// paintStatus renders the card Statuser trailer right-aligned at end if it fits within limit.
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

// paintSelection highlights the text of selected content cells while masking areas covered by sheets, overlays, toasts, and tray.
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
	// Exclude areas covered by the sheet, zoomed/dragged tiles, and higher floats.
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
	// Exclude overlay, parting overlay, toasts, and tray frames.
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
	// Text that scrolls under the sweep is highlighted only where it shows, never over what sits above and below it in the card.
	top, bottom := 0, r.H
	if sc := s.scroller; sc != nil {
		top, bottom = sc.SweepArea()
	}
	t := m.theme
	for y := max(top, 0); y < min(bottom, r.H); y++ {
		s.kept = s.runs(y, s.kept[:0])
		for _, run := range s.kept {
			for x := max(run.From, 0); x < min(run.To, r.W); x++ {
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
}

// paintBackdrop dims the stage behind overlays (leaving the open palette field and bell bright) with banded image dimming.
func (m *Model) paintBackdrop(amount float64) {
	if m.theme.Plain {
		return
	}
	t := m.theme
	// Cache shaded colors per veil step across frames.
	shader := func(dim float64) func(color.Color) color.Color {
		shades := m.dimmed.at(m.look, dim)
		// Fast-path consecutive cells with identical colors.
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
	// Quantize backdrop reveal into fadeSteps for banded image updates.
	clear := int(fadeSteps) - int(math.Round(amount*fadeSteps))
	var whole func(color.Color) color.Color
	if clear > 0 {
		whole = shader(backdropDim)
	}
	fx, fw := m.fieldBox()
	open := m.docked() != nil
	// Keep the notification bell clickable and un-dimmed above the backdrop.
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
			// Strip graphics markers under the backdrop so terminal images clear cleanly.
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

// Toast text wrapping limits and maximum visible toast line count.
const (
	toastTextLeast = 6
	toastTextMin   = 32
	toastTextMax   = 56
	maxToastLines  = 3
)

// widestMark returns the maximum display width across notification level icons.
func (m *Model) widestMark() int {
	g := m.theme.Glyphs
	return max(ansi.StringWidth(g.Info), ansi.StringWidth(g.Success), ansi.StringWidth(g.Warn), ansi.StringWidth(g.Fail))
}

// markLead returns the text indent after a notification level icon.
func (m *Model) markLead() int { return max(space.Lead, m.widestMark()+1) }

// toastFits reports whether a w-by-h toast fits within screen margins.
func (m *Model) toastFits(w, h int) bool {
	return w <= m.width-2*m.edgeX() && h <= m.height-m.toastTop()
}

// toastRoom reports whether the screen can fit at least a compact toast chip.
func (m *Model) toastRoom() bool {
	return m.toastFits(2+2*m.insetX()+m.widestMark(), 2+2*space.InsetY+1)
}

// noteWidth computes the wrapped text width for notifications within stage bounds.
func (m *Model) noteWidth(extra int) int {
	w := min(max(m.width/3, toastTextMin), toastTextMax)
	room := m.width - 2*m.edgeX() - 2 - 2*m.insetX() - m.markLead() - extra
	return max(min(w, room), toastTextLeast)
}

// wrapNote wraps text into width-column lines with trailing spaces trimmed.
func wrapNote(text string, width int) []string {
	lines := strings.Split(render.Wrap(text, max(width, 1)), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " ")
	}
	return lines
}

// toastBox returns the screen box and alpha for tt in the current frame, or false if hidden.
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

// toastAt returns the topmost toast at (x, y), including toasts sliding out.
func (m *Model) toastAt(x, y int) *toast {
	for i := len(m.toasts) - 1; i >= 0; i-- {
		if b, _, ok := m.toastBox(m.toasts[i]); ok && b.contains(x, y) {
			return m.toasts[i]
		}
	}
	return nil
}

// paintToasts renders stacked toasts in the top-right corner with level borders and close buttons.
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

// toastRing returns the border color for a toast of level, brightened when hovered.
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

// toastKey is the cache key for toast dimensions and wrapped rows.
type toastKey struct {
	look          uint64
	width, height int
}

// toastLook caches computed toast frame dimensions and rendered row strips.
type toastLook struct {
	key          toastKey
	ok, chip     bool
	w, h, px, py int
	rows         []strip[toastKey]
}

// toastRows computes and caches wrapped, line-clamped toast rows (or a compact chip on tiny screens).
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
		ell := t.Glyphs.Ellipsis
		ew := ansi.StringWidth(ell)
		if textW <= ew {
			last = ansi.Truncate(ell, textW, "")
		} else if ansi.StringWidth(last)+ew > textW {
			last = ansi.Truncate(last, textW-ew, "") + ell
		} else {
			last += ell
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

// levelLook returns the icon and color for notification level.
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

// perimeter calls fn clockwise for every border cell of box (x, y, w, h).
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

// paintClose renders the top-border close button with focus brightness and hover highlight.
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
	// Pad both sides with Surface cells so the button separates from the border line.
	blank := uv.Style{Bg: t.Surface}
	m.put(face, x-1, 0, " ", blank)
	m.put(face, x, 0, " ", st)
	m.put(face, x+1, 0, t.Glyphs.Close, st)
	m.put(face, x+2, 0, " ", st)
	m.put(face, x+closeW, 0, " ", blank)
}

// ringColors computes clockwise border colors for key including focus gradient, urgency pulse, grip, and cascade.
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

// flowStride quantizes gradient rotation on large perimeters to avoid unnecessary full-border redraws.
const flowStride = 64

// turn returns the quantized gradient offset around an n-cell perimeter.
func (m *Model) turn(n int) int {
	turn := int(m.phase)
	return turn - turn%max(1, n/flowStride)
}

// bracket reports whether perimeter index k falls on the top-left or bottom-right corner accents.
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

// beat returns the current urgency pulse factor in [0.1, 1.0], or 1.0 when motion is off.
func (m *Model) beat() float64 {
	if m.motion == 0 {
		return 1
	}
	return 0.55 + 0.45*math.Sin(m.phase*pulseSpeed)
}

// cascadeIntensity returns the comet highlight intensity at perimeter index k.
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

// perimIndex returns the clockwise perimeter cell index nearest to frame-relative (px, py).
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

// maxRings caps the per-perimeter-length gradient cache.
const maxRings = 16

// ring returns a cached n-color gradient for border rendering.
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

// cursor returns the terminal cursor in screen coordinates for the palette or active card, or nil if hidden/blurred.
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

// maxGlyphs caps the measured grapheme cell cache.
const maxGlyphs = 4096

// put writes one styled grapheme cell to buf using a cached cell template.
func (m *Model) put(buf screen, x, y int, s string, st uv.Style) {
	if x < 0 || y < 0 {
		return
	}
	c, ok := m.glyphs[s]
	if !ok {
		// Clone s so the cache key does not retain large backing strings.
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

// shadeCache caches shaded/dimmed colors per theme look and strength.
type shadeCache struct {
	look uint64
	size int
	by   map[float64]map[color.Color]color.Color
}

// at returns the color cache map for (look, amount), resetting on theme change or overflow.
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

// screen wraps uv.Buffer with grapheme width measurement matching lipgloss.
type screen struct {
	*uv.Buffer
}

// frame reallocates m.buf only when screen dimensions change.
func (m *Model) frame() screen {
	if m.buf.Buffer == nil || m.buf.Width() != m.width || m.buf.Height() != m.height {
		m.buf = screen{uv.NewBuffer(m.width, m.height)}
	}
	return m.buf
}

func (screen) WidthMethod() uv.WidthMethod { return uv.WidthMethod(ansi.GraphemeWidth) }

// paintHints renders bottom-border action buttons and records their clickable spans, scrolling to keep the selected button visible.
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

// buttonKey describes the shortcut assigned to a card button (own=true when handled ahead of the keymap).
type buttonKey struct {
	chord string
	own   bool
}

// buttonDigits defines the numeric shortcut assignment order for card buttons.
const buttonDigits = "1234567890"

// buttonKeys assigns unique shortcut keys to card hints, respecting explicit Hint.Key, bound actions, secondary By actions, and typing state.
func (m *Model) buttonKeys(e *entry, hints []Hint) []buttonKey {
	out := make([]buttonKey, len(hints))
	texted := TakesText(e.card)
	// Suppress digit shortcuts while the notification tray is open.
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
	// Cache per-chord action lookups for e.
	binds := map[string]string{}
	bound := func(chord string) string {
		id, known := binds[chord]
		if !known {
			id = m.bound(e, keys.Press(chord))
			binds[chord] = id
		}
		return id
	}
	// fires reports whether pressing chord executes action directly.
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
		// Fall back to the secondary action's bound key when provided.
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
		if key := m.keys.Display(hints[i].Action); key != "" {
			if !prompt && fires(key, hints[i].Action) && take(i, key, false) {
				continue
			}
			if prompt && typing && bound(key) == hints[i].Action && take(i, key, false) {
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

// givenKey validates and formats an explicit Hint.Key ('y', 'n', or a digit).
func givenKey(key string) (string, bool) {
	chord, err := keys.Parse(key)
	if err != nil || chord != "y" && chord != "n" && !keys.Button(chord) {
		return "", false
	}
	return keys.Format(chord), true
}

// pressed checks whether msg matches an own-handled button shortcut on target.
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

// hintsKey is the cache key for rendered bottom-border buttons.
type hintsKey struct {
	look, keys, lang uint64
	w, button, first int
	hovered          bool
	hot              string
	keyed            string
}

// laidHints caches rendered button strips, action order, selection state, and click spans.
type laidHints struct {
	from          []Hint
	row           strip[hintsKey]
	buttons       []string
	button, first int
	spans         []hintSpan
}

// layHints computes visible button layout, overflow dropping/scrolling, and clickable spans.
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
	// Reserve corners and 1-cell padding at both ends of the button row.
	room := key.w - 2*edgeLead - 2
	if len(labels) == 0 || room <= 0 {
		c.buttons = c.buttons[:0]
		c.row.set(m, key, "", 0)
		return
	}
	if c.button >= len(labels) {
		c.button = 0
	}
	// span returns the rendered column width of button i.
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
	// Drop middle buttons from right to left when total width exceeds room.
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
				// Hide all buttons if even a single button cannot fit.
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
	// Offset spans from the frame's left edge.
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

// buttonLabel returns the capitalized display label for hint h.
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

// paintFooter renders left and right footer segments into the bottom border and records clickable spans.
func (m *Model) paintFooter(face screen, e *entry, line FooterLine, sx, w, h int) {
	e.hints, e.buttons = e.hints[:0], e.buttons[:0]
	room := footerRoom(w)
	c := &e.chrome.footer
	key := footerKey{look: m.look, left: line.Left, right: line.Right, room: room}
	if c.left.stale(key) || c.right.stale(key) {
		m.layFooter(c, key)
	}
	lw, rw := c.lw, c.rw
	// Offset left and right segments past corners and padding.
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

// footerRoom returns the combined column budget for left and right footer segments.
func footerRoom(w int) int { return w - 2*edgeLead - 4 - edgeGap }

// footerOf returns the Footer implementation for c or its active tab.
func footerOf(c Card) (Footer, bool) {
	if g, grouped := c.(*Tabs); grouped {
		return footerOf(g.current())
	}
	f, ok := c.(Footer)
	return f, ok
}

// footerLine queries c.Footer(room) and reports whether non-empty footer content exists.
func footerLine(c Card, room int) (FooterLine, bool) {
	f, ok := footerOf(c)
	if !ok || room <= 0 {
		return FooterLine{}, false
	}
	line := f.Footer(room)
	return line, line.Left != "" || line.Right != ""
}

// lineOf returns the Liner Line for c or its active tab.
func lineOf(c Card) (Line, bool) {
	if g, grouped := c.(*Tabs); grouped {
		return lineOf(g.current())
	}
	if l, ok := c.(Liner); ok {
		return l.Line(), true
	}
	return Line{}, false
}

// holderOf returns the FactsHolder implementation for c or its active tab.
func holderOf(c Card) (FactsHolder, bool) {
	if g, grouped := c.(*Tabs); grouped {
		return holderOf(g.current())
	}
	h, ok := c.(FactsHolder)
	return h, ok
}

// lineFits reports whether Doing, all Facts, and the longest title fit together within room.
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

// lineKey is the cache key for top-border status lines.
type lineKey struct {
	look                 uint64
	doing, facts, titles string
	room                 int
	lit                  float64
}

// laidLine caches fitted facts count, selected title index, and rendered row strip.
type laidLine struct {
	shown, form int
	row         strip[lineKey]
}

// paintLine renders the top-border status line beside the best-fitting title and records its click range.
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

// lineSep separates segments of a top-border status line.
const lineSep = " · "

// lineWidth returns the column width of l with n facts and side padding.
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

// fitLine picks all facts (with longest title) or none (with Doing and best-fitting title) to fit room.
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

// lineText formats the top-border status line with n facts, or "" if empty or wider than room.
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

// footerKey is the cache key for a card footer.
type footerKey struct {
	look        uint64
	left, right string
	room        int
}

// laidFooter caches rendered left/right footer strips and widths.
type laidFooter struct {
	lw, rw      int
	left, right strip[footerKey]
}

// layFooter renders left and right footer strips within key.room and backfills Surface background.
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

// sideOf returns the frame edge corresponding to clockwise perimeter index k.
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
