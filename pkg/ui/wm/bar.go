package wm

import (
	"image/color"
	"math"
	"slices"
	"strconv"
	"strings"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/anim"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// What a workspace or a waiting item reports, later signals needing the person more
type Signal int

const (
	Idle Signal = iota
	Working
	Fresh
	Failed
	Blocked
)

// Live state of one workspace as its chip shows it
type Lane struct {
	Name   string
	Signal Signal
	// Text after the signal mark, such as the tool running and how long the run has taken
	Detail string
}

// Item waiting on the person, shown in the field until its action serves it
type Notice struct {
	Text   string
	Signal Signal
	// Items queued behind this one
	More   int
	Action string
}

// Color role of a dial
type SegmentStyle int

const (
	Plain SegmentStyle = iota
	Dim
	Cool
	Warm
	Hot
	Good
	Bad
)

// Control at the right of the bar that fires its action when clicked
type Segment struct {
	Text   string
	Style  SegmentStyle
	Action string
}

// Everything the app shows on the bar for one frame
type Status struct {
	Lanes  map[*Workspace]Lane
	Notice Notice
	// Least important first, dropped from the left when the bar runs out of room
	Dials []Segment
}

// Chip of one workspace on the bar with the pieces of its label
type chip struct {
	x, w  int
	ws    *Workspace
	lane  Lane
	parts []chipPart
}

// Dial placed on the bar
type dial struct {
	x, w int
	seg  Segment
}

// Kind of bar part under the pointer
type barKind int

const (
	barNone barKind = iota
	barChip
	barNew
	barClose
	barField
	barDial
)

// Bar part under the pointer with the index of its chip or dial
type barSpot struct {
	kind barKind
	i    int
}

const (
	newChip = " + "
	// Columns kept clear between the chips, the field and the dials
	barGap = 2
	// Narrowest the field shrinks to before it hides
	fieldMin = 8
	// Width the field keeps while chips and dials still have room to give
	fieldEase = 40
	// Widest the field grows while it shows its own text
	fieldMax = 56
	// Most rows the sheet under the field lists
	sheetRows = 14
	// Widest the detail after a lane mark runs
	detailCols = 16
	// Spinner frames per unit of flow phase
	spinRate = 0.5
)

// Name columns a chip keeps at each detail level, the last level dropping the name and the detail
var nameCols = [...]int{18, 8, 0}

// Role of one piece of a chip label, each painted in its own weight and color
type chipRole int

const (
	chipNumber chipRole = iota
	chipName
	chipMark
	chipDetail
	chipClosing
	chipPad
	chipNotch
)

// Piece of a chip label with its role
type chipPart struct {
	text string
	role chipRole
}

// Lane chip pieces at a level, the notch leading the active one and a close mark when several are open
func (m *Model) chipParts(i int, l Lane, level int) []chipPart {
	g := m.theme.Glyphs
	lead := chipPart{" ", chipPad}
	if i == m.active {
		lead = chipPart{g.Notch, chipNotch}
	}
	parts := []chipPart{lead, {strconv.Itoa(i + 1), chipNumber}}
	if name := strs.Line(l.Name); nameCols[level] > 0 && name != "" {
		parts = append(parts, chipPart{" " + ansi.Truncate(name, nameCols[level], g.Ellipsis), chipName})
	}
	if mark := m.signalMark(l.Signal); mark != "" {
		parts = append(parts, chipPart{" " + mark, chipMark})
	}
	if detail := strs.Line(l.Detail); level == 0 && detail != "" {
		parts = append(parts, chipPart{" " + ansi.Truncate(detail, detailCols, g.Ellipsis), chipDetail})
	}
	if i == m.active && len(m.spaces) > 1 {
		parts = append(parts, chipPart{" " + g.Close, chipClosing})
	}
	return append(parts, chipPart{" ", chipPad})
}

func partsWidth(parts []chipPart) int {
	w := 0
	for _, p := range parts {
		w += ansi.StringWidth(p.text)
	}
	return w
}

// Mark of a signal, the spinner frame of the moment while working and nothing while idle
func (m *Model) signalMark(s Signal) string {
	g := m.theme.Glyphs
	switch s {
	case Working:
		return g.Spinner[int(m.phase*spinRate)%len(g.Spinner)]
	case Fresh:
		return g.Check
	case Failed:
		return g.Fail
	case Blocked:
		return g.Flag
	}
	return ""
}

// Color a signal is painted in, a waiting approval beating with the urgency pulse
func (m *Model) signalColor(s Signal) color.Color {
	t := m.theme
	switch s {
	case Working:
		return t.Alive
	case Fresh:
		return t.Ice
	case Failed:
		return t.Alarm
	case Blocked:
		return theme.Mix(t.TextDim, t.Pulse, m.beat())
	}
	return t.TextDim
}

// Status the app reports for this frame, empty while it reports none
func (m *Model) barStatus() Status {
	if m.report == nil {
		return Status{}
	}
	return m.report()
}

// What the bar was last fitted from: the width and margin, the theme, the keys and the language its words come from, the spinner frame
// while something works, the spaces in order with the lane of each, the waiting item, the dials as padded and how many the app reported,
// the field an open palette wants, and the fit kept from the frame before
type barFit struct {
	ok                           bool
	width, gap, active, reported int
	look, keys, lang             uint64
	spin                         int
	spaces                       []*Workspace
	lanes, now                   []Lane
	notice                       Notice
	dials                        []Segment
	docked                       bool
	want                         int
	level, kept, field, compact  int
}

// Reports whether the bar was last fitted from what it would be fitted from now, the fit it kept included, else takes what it is fitted
// from now as what it was fitted from
func (f *barFit) holds(m *Model, st Status, dials []Segment) bool {
	f.now = f.now[:0]
	working := st.Notice.Signal == Working
	for _, ws := range m.spaces {
		l := st.Lanes[ws]
		f.now = append(f.now, l)
		working = working || l.Signal == Working
	}
	// The mark of a working lane is the spinner frame of the moment, whose width the chips are fitted with
	spin := -1
	if g := m.theme.Glyphs.Spinner; working && len(g) > 0 {
		spin = int(m.phase*spinRate) % len(g)
	}
	want, docked := 0, m.docked()
	if docked != nil {
		want = docked.Wants()
	}
	keys, words := m.keys.Version(), lang.Version()
	if f.ok && f.width == m.width && f.gap == m.gapOutX && f.active == m.active && f.reported == len(st.Dials) && f.look == m.look &&
		f.keys == keys && f.lang == words && f.spin == spin && f.notice == st.Notice && f.docked == (docked != nil) && f.want == want &&
		f.level == m.barLevel && f.kept == m.barKept && f.field == m.barField && f.compact == m.barCompact &&
		slices.Equal(f.spaces, m.spaces) && slices.Equal(f.lanes, f.now) && slices.Equal(f.dials, dials) {
		return true
	}
	f.ok, f.width, f.gap, f.active, f.reported, f.look, f.keys, f.lang, f.spin = true, m.width, m.gapOutX, m.active, len(st.Dials), m.look, keys, words, spin
	f.notice, f.docked, f.want = st.Notice, docked != nil, want
	f.level, f.kept, f.field, f.compact = m.barLevel, m.barKept, m.barField, m.barCompact
	f.spaces, f.lanes, f.dials = append(f.spaces[:0], m.spaces...), append(f.lanes[:0], f.now...), append(f.dials[:0], dials...)
	return false
}

// Fits chips, field and dials on the row, the field narrowing first and the mode dial leaving last, fitted again only when something it
// fits from changed
func (m *Model) layoutBar() {
	st := m.withSheets(m.barStatus())
	m.notice = st.Notice
	dials := m.barDials[:0]
	for _, d := range st.Dials {
		if d.Text != "" {
			dials = append(dials, d)
		}
	}
	m.barDials = dials
	dials = m.steadyDials(dials)
	if m.fitted.holds(m, st, dials) {
		return
	}
	level, kept, fw := m.fitBar(m.width, st.Lanes, dials)
	// The bar gives room back only once it fits with some to spare, so a clock or a counter growing a cell never makes it shuffle
	if compact := level*len(st.Dials) + len(dials) - kept; compact < m.barCompact {
		if l, k, f := m.fitBar(m.width-barSlack, st.Lanes, dials); l*len(st.Dials)+len(dials)-k < m.barCompact {
			level, kept, fw = l, k, f
		} else {
			level, kept, fw = m.barLevel, min(m.barKept, len(dials)), m.barField
		}
	}
	m.barLevel, m.barKept, m.barField = level, kept, fw
	m.barCompact = level*len(st.Dials) + len(dials) - kept
	m.placeChips(level, st.Lanes)
	m.placeDials(dials[len(dials)-kept:])
	m.placeField(fw)
}

// Columns the bar keeps free before it gives room back
const barSlack = 4

// What tells a dial from the others from frame to frame: its action, else its style and its place counted from the right
type dialKey struct {
	action string
	style  SegmentStyle
	from   int
}

// Widest a dial has been while shown, its text as last padded to that width, and the count of the fit that last saw it
type dialWidth struct {
	w            int
	text, padded string
	seen         uint64
}

// Dials padded to the widest each has been while shown, so their texts changing width never moves what stands beside them. A dial whose
// text stayed the same keeps the text it was padded to, so a frame pads nothing again
func (m *Model) steadyDials(dials []Segment) []Segment {
	if m.dialWidths == nil {
		m.dialWidths = map[dialKey]dialWidth{}
	}
	m.dialGen++
	out := m.steadied[:0]
	for i, d := range dials {
		key := dialKey{action: d.Action}
		if d.Action == "" {
			key = dialKey{style: d.Style, from: len(dials) - i}
		}
		was, known := m.dialWidths[key]
		if !known || was.text != d.Text {
			tw := ansi.StringWidth(d.Text)
			was.w = max(tw, was.w)
			was.text, was.padded = d.Text, d.Text+strings.Repeat(" ", was.w-tw)
		}
		was.seen = m.dialGen
		m.dialWidths[key] = was
		d.Text = was.padded
		out = append(out, d)
	}
	m.steadied = out
	for key, was := range m.dialWidths {
		if was.seen != m.dialGen {
			delete(m.dialWidths, key)
		}
	}
	return out
}

// Detail level of the chips, the dials kept from the most important and the width of the field when the bar fits into width columns, the field
// narrowing first and the least important dials going before the chips lose their names
func (m *Model) fitBar(width int, lanes map[*Workspace]Lane, dials []Segment) (level, kept, fw int) {
	want := m.fieldWant()
	floor := min(want, fieldEase)
	for {
		need := m.barNeed(level, lanes, dials)
		if rest := width - need - barGap - 2; floor > 0 && rest >= floor {
			return level, len(dials), min(want, rest)
		}
		if floor == 0 && need <= width {
			return level, len(dials), 0
		}
		switch {
		case level == 0:
			level = 1
		case len(dials) > 1:
			dials = dials[1:]
		case level == 1:
			level = 2
		case floor > fieldMin:
			floor = fieldMin
		case floor > 0:
			floor = 0
		case len(dials) > 0:
			dials = nil
		default:
			return level, len(dials), 0
		}
	}
}

// Columns the chips at a level and the dials take with the margins and the new chip
func (m *Model) barNeed(level int, lanes map[*Workspace]Lane, dials []Segment) int {
	need := 2*m.gapOutX + len(newChip)
	for i, ws := range m.spaces {
		need += partsWidth(m.chipParts(i, lanes[ws], level))
	}
	if dw := m.dialsWidth(dials); dw > 0 {
		need += barGap + dw
	}
	return need
}

// Lays the chips out from the stage margin and points the highlight at the active one
func (m *Model) placeChips(level int, lanes map[*Workspace]Lane) {
	m.chips = m.chips[:0]
	x := m.gapOutX
	for i, ws := range m.spaces {
		l := lanes[ws]
		parts := m.chipParts(i, l, level)
		w := partsWidth(parts)
		m.chips = append(m.chips, chip{x: x, w: w, ws: ws, lane: l, parts: parts})
		if i == m.active {
			m.chipX.Set(float64(x))
			m.chipW.Set(float64(w))
		}
		x += w
	}
	if m.motion == 0 {
		m.chipX.Snap()
		m.chipW.Snap()
	}
}

// Text between two dials
func (m *Model) dialSep() string { return " " + m.theme.Glyphs.Sep + " " }

func (m *Model) dialsWidth(segs []Segment) int {
	w := 0
	for i, s := range segs {
		if i > 0 {
			w += ansi.StringWidth(m.dialSep())
		}
		w += ansi.StringWidth(s.Text)
	}
	return w
}

// Lays the dials out so the last ends at the stage margin
func (m *Model) placeDials(segs []Segment) {
	m.dials = m.dials[:0]
	sep := ansi.StringWidth(m.dialSep())
	x := m.width - m.gapOutX - m.dialsWidth(segs)
	for i, s := range segs {
		if i > 0 {
			x += sep
		}
		w := ansi.StringWidth(s.Text)
		m.dials = append(m.dials, dial{x: x, w: w, seg: s})
		x += w
	}
}

// Centers the field between chips and dials, or wide on the whole row while a palette types into it
func (m *Model) placeField(fw int) {
	x, w := m.width/2, fw
	switch {
	case m.docked() != nil:
		x, w = m.openField()
	case fw > 0:
		lo := m.chipsEnd() + len(newChip) + barGap + 1
		hi := m.width - m.gapOutX - 1 - fw
		if len(m.dials) > 0 {
			hi = m.dials[0].x - barGap - 1 - fw
		}
		x = min(max((m.width-fw)/2, lo), max(hi, lo))
	}
	m.fieldX.Set(float64(x))
	m.fieldW.Set(float64(w))
	if m.motion == 0 {
		m.fieldX.Snap()
		m.fieldW.Snap()
	}
}

// Box of the field while a palette types into it, centered on the bar: three fifths of it, more where the rows of the palette need
// more to show whole and the bar has it
func (m *Model) openField() (int, int) {
	want := max(m.width*3/5, 44)
	if p := m.docked(); p != nil {
		want = max(want, p.Wants()+2*m.padX)
	}
	w := max(min(want, m.width-2*m.gapOutX-2), 1)
	return (m.width - w) / 2, w
}

// Column and width the field is painted at this frame, between its caps
func (m *Model) fieldBox() (int, int) {
	return int(math.Round(m.fieldX.Pos)), int(math.Round(m.fieldW.Pos))
}

// Palette open as the overlay, which types into the field, nil while none is
func (m *Model) docked() *Palette {
	if m.overlay == nil {
		return nil
	}
	p, _ := m.overlay.card.(*Palette)
	return p
}

// Mark, words, queued count and key a closed field shows
type fieldText struct {
	mark  string
	tint  color.Color
	words string
	more  string
	key   string
	// Color of the key, the tint when unset
	keyTint color.Color
}

// Words, count and key of the closed field as last made, with the waiting item and the versions of the keys and the language they were
// made from
type fieldWords struct {
	ok          bool
	notice      Notice
	keys, words uint64
	text, more  string
	key         string
}

// Waiting item the app raised, else the empty field of the palette with the key that opens it. Its mark and tint follow the moment, the
// spinner and the pulse; its words, count and key are made again only once the item, the keys or the language changed
func (m *Model) closedField() fieldText {
	t := m.theme
	n := m.notice
	c := &m.fieldWords
	if keys, words := m.keys.Version(), lang.Version(); !c.ok || c.notice != n || c.keys != keys || c.words != words {
		c.ok, c.notice, c.keys, c.words, c.more = true, n, keys, words, ""
		if n.Text != "" {
			c.text, c.key = strs.Line(n.Text), m.keys.Display(n.Action)
			if n.More > 0 {
				c.more = "+" + strconv.Itoa(n.More)
			}
		} else {
			c.text, c.key = lang.T("Search commands"), m.keys.Display("palette")
		}
	}
	if n.Text != "" {
		return fieldText{mark: m.signalMark(n.Signal), tint: m.signalColor(n.Signal), words: c.text, more: c.more, key: c.key}
	}
	return fieldText{mark: t.Glyphs.Prompt, tint: t.Accent, words: c.text, key: c.key, keyTint: t.TextDim}
}

// Columns the closed field wants for its text and key, within its bounds
func (m *Model) fieldWant() int {
	ft := m.closedField()
	w := 1 + ansi.StringWidth(ft.mark) + 1 + ansi.StringWidth(ft.words) + 1
	if ft.more != "" {
		w += 1 + ansi.StringWidth(ft.more)
	}
	if ft.key != "" {
		w += 2 + ansi.StringWidth(ft.key)
	}
	return min(max(w, fieldMin), fieldMax)
}

// Bar part under column x, the field first since it paints over the rest while open
func (m *Model) barAt(x int) barSpot {
	if fx, fw := m.fieldBox(); fw >= 3 && x >= fx-1 && x <= fx+fw {
		return barSpot{kind: barField}
	}
	for i, d := range m.dials {
		if x >= d.x && x < d.x+d.w {
			return barSpot{kind: barDial, i: i}
		}
	}
	if end := m.chipsEnd(); x >= end && x < end+len(newChip) {
		return barSpot{kind: barNew}
	}
	for i, c := range m.chips {
		if x < c.x || x >= c.x+c.w {
			continue
		}
		if i == m.active && len(m.spaces) > 1 && x == c.x+c.w-2 {
			return barSpot{kind: barClose, i: i}
		}
		return barSpot{kind: barChip, i: i}
	}
	return barSpot{}
}

// Column right after the last chip, where the new chip starts
func (m *Model) chipsEnd() int {
	if n := len(m.chips); n > 0 {
		return m.chips[n-1].x + m.chips[n-1].w
	}
	return m.gapOutX
}

func (m *Model) stepBar(dt float64) bool {
	springs := []*anim.Value{&m.chipX, &m.chipW, &m.fieldX, &m.fieldW}
	moving := false
	for _, v := range springs {
		if m.motion == 0 {
			v.Snap()
			continue
		}
		moving = v.StepCells(dt/m.motion) || moving
	}
	return moving
}

// Foreground of a dial style
func (m *Model) styleColor(s SegmentStyle) color.Color { return segmentColor(m.theme, s) }

// Foreground a theme paints a color role in
func segmentColor(t theme.Theme, s SegmentStyle) color.Color {
	switch s {
	case Dim:
		return t.TextDim
	case Cool:
		return t.Ice
	case Warm:
		return t.Accent
	case Hot:
		return t.Pulse
	case Good:
		return t.Alive
	case Bad:
		return t.Alarm
	}
	return t.Text
}

// Colors the chips are painted in this frame, mixed once for all their cells: the wash of the highlight, the raised surface under the
// pointer, the half lit names and the beat of an urgent chip
type chipInks struct {
	tint, raised, name, beat color.Color
}

// Colors the chips are painted in this frame
func (m *Model) chipColors() chipInks {
	t := m.theme
	return chipInks{tint: m.chipTint(), raised: theme.Mix(t.Bg, t.Steel, 0.4), name: theme.Mix(t.TextDim, t.Text, 0.5),
		beat: theme.Mix(t.TextDim, t.Pulse, m.beat())}
}

// Style of one chip piece, lit on the highlight, pulsing when urgent and raised under the pointer
func (m *Model) chipStyle(i int, c chip, role chipRole, lit bool, inks chipInks) uv.Style {
	t := m.theme
	ws := c.ws
	hot := m.hot == barSpot{kind: barChip, i: i}
	st := uv.Style{Fg: t.TextDim, Bg: t.Bg}
	switch {
	case lit:
		st = uv.Style{Fg: t.Text, Bg: inks.tint}
	case ws.urgent:
		st = uv.Style{Fg: inks.beat, Bg: t.Bg, Attrs: uv.AttrBold}
	case hot:
		st.Fg = t.Text
		if !t.Plain {
			st.Bg = inks.raised
		}
	}
	switch role {
	case chipNotch:
		st.Fg = t.Accent
	case chipNumber:
		st.Attrs |= uv.AttrBold
		if !ws.urgent {
			st.Fg = t.Text
		}
	case chipName:
		if !lit && !ws.urgent && !hot {
			st.Fg = inks.name
		}
	case chipMark:
		st.Attrs |= uv.AttrBold
		st.Fg = m.signalColor(c.lane.Signal)
	case chipDetail:
		st.Attrs &^= uv.AttrBold
		st.Fg = t.TextDim
	case chipClosing:
		if lit {
			st.Fg = theme.Mix(t.TextDim, t.Alarm, 0.5)
			if m.hot.kind == barClose {
				st.Fg = t.Alarm
			}
		}
	}
	return st
}

// Background of the active chip, a faint ice wash or the steel of a palette that cannot blend
func (m *Model) chipTint() color.Color {
	t := m.theme
	if t.Plain {
		return t.Steel
	}
	return theme.Mix(t.Bg, t.Ice, 0.12)
}

// Writes text one grapheme per cell from column x styled by column and returns the column after it
func (m *Model) write(buf screen, x, y int, s string, style func(x int) uv.Style) int {
	for s != "" && x < m.width {
		g, w := ansi.FirstGraphemeCluster(s, ansi.GraphemeWidth)
		if g == "" {
			break
		}
		s = s[len(g):]
		if w == 0 {
			continue
		}
		m.put(buf, x, y, g, style(x))
		x += w
	}
	return x
}

// One style for every cell
func flat(st uv.Style) func(int) uv.Style { return func(int) uv.Style { return st } }

// Draws the lane chips with the gliding highlight, the dials at the right, then the field over them
func (m *Model) paintBar(buf screen) {
	t := m.theme
	if m.width == 0 || m.height == 0 {
		return
	}
	m.layoutBar()
	buf.FillArea(&uv.Cell{Content: " ", Width: 1, Style: uv.Style{Bg: t.Bg}}, uv.Rect(0, 0, m.width, barHeight))
	hx := int(math.Round(m.chipX.Pos))
	hw := int(math.Round(m.chipW.Pos))
	inks := m.chipColors()
	for x := max(hx, 0); x < hx+hw && x < m.width; x++ {
		m.put(buf, x, 0, " ", uv.Style{Bg: inks.tint})
	}
	for i, c := range m.chips {
		x := c.x
		for _, p := range c.parts {
			x = m.write(buf, x, 0, p.text, func(cx int) uv.Style { return m.chipStyle(i, c, p.role, cx >= hx && cx < hx+hw, inks) })
		}
	}
	newFg, newBg := t.TextDim, t.Bg
	if m.hot.kind == barNew {
		newFg, newBg = t.Bg, t.Accent
	}
	m.write(buf, m.chipsEnd(), 0, newChip, flat(uv.Style{Fg: newFg, Bg: newBg, Attrs: uv.AttrBold}))
	m.paintDials(buf)
	m.paintField(buf)
}

// Draws the dials with separators, raising the one under the pointer when it has an action
func (m *Model) paintDials(buf screen) {
	t := m.theme
	sep := m.dialSep()
	sw := ansi.StringWidth(sep)
	fx, fw := m.openField()
	for i, d := range m.dials {
		// An open field hides the dials it would cut through rather than leaving pieces of them beside it
		if m.docked() != nil && d.x-sw < fx+fw+1 && d.x+d.w > fx-1 {
			continue
		}
		if i > 0 {
			m.write(buf, d.x-sw, 0, sep, flat(uv.Style{Fg: t.Steel, Bg: t.Bg}))
		}
		st := uv.Style{Fg: m.styleColor(d.seg.Style), Bg: t.Bg}
		if m.hot == (barSpot{kind: barDial, i: i}) && d.seg.Action != "" {
			st.Attrs |= uv.AttrBold
			if !t.Plain {
				st.Bg = theme.Mix(t.Bg, t.Steel, 0.4)
			}
		}
		m.write(buf, d.x, 0, d.seg.Text, flat(st))
	}
}

// Surface of the field, tinted by a waiting item and raised under the pointer while closed
func (m *Model) fieldBg() color.Color {
	t := m.theme
	bg := t.Surface
	if t.Plain || m.docked() != nil {
		return bg
	}
	if n := m.notice; n.Text != "" {
		amount := 0.16
		if n.Signal == Blocked {
			amount = 0.08 + 0.14*m.beat()
		}
		bg = theme.Mix(t.Surface, m.signalColor(n.Signal), amount)
	}
	if m.hot.kind == barField {
		bg = theme.Mix(bg, t.Steel, 0.45)
	}
	return bg
}

// Draws the field holding the palette input, a waiting item or the way into the commands
func (m *Model) paintField(buf screen) {
	m.caret = -1
	fx, fw := m.fieldBox()
	if fw < 3 {
		return
	}
	t := m.theme
	bg := m.fieldBg()
	for x := max(fx, 0); x < fx+fw && x < m.width; x++ {
		m.put(buf, x, 0, " ", uv.Style{Bg: bg})
	}
	left, right := fx+1, min(fx+fw-1, m.width)
	if p := m.docked(); p != nil {
		m.paintInput(buf, p, left, right, bg)
		return
	}
	ft := m.closedField()
	if kw := ansi.StringWidth(ft.key); kw > 0 && right-left >= kw+2+fieldMin {
		keyTint := ft.keyTint
		if keyTint == nil {
			keyTint = ft.tint
		}
		m.write(buf, right-kw, 0, ft.key, flat(uv.Style{Fg: keyTint, Bg: bg}))
		right -= kw + 2
	}
	x := m.write(buf, left, 0, ft.mark, flat(uv.Style{Fg: ft.tint, Bg: bg, Attrs: uv.AttrBold})) + 1
	wordsFg := t.Text
	if m.notice.Text == "" {
		wordsFg = t.TextDim
	}
	more := 0
	if ft.more != "" {
		more = 1 + ansi.StringWidth(ft.more)
	}
	x = m.write(buf, x, 0, ansi.Truncate(ft.words, max(right-x-more, 0), t.Glyphs.Ellipsis), flat(uv.Style{Fg: wordsFg, Bg: bg}))
	if more > 0 && x+more <= right {
		m.write(buf, x+1, 0, ft.more, flat(uv.Style{Fg: t.TextDim, Bg: bg}))
	}
}

// Draws the query of the open palette with its match count or prompt keys and places the caret
func (m *Model) paintInput(buf screen, p *Palette, left, right int, bg color.Color) {
	t := m.theme
	x := m.write(buf, left, 0, t.Glyphs.Prompt, flat(uv.Style{Fg: t.Accent, Bg: bg})) + 1
	tail := m.inputTail(p, bg)
	if tw := spansWidth(tail); tw > 0 && right-x >= tw+2+fieldMin {
		tx := right - tw
		for _, s := range tail {
			tx = m.write(buf, tx, 0, s.text, flat(s.st))
		}
		right -= tw + 2
	}
	if right <= x {
		return
	}
	c := &m.typed
	key := inputKey{p: p, look: p.look, w: right - x, bg: bg, placeholder: p.Placeholder, query: p.Query(), cursor: p.input.Cursor(),
		whole: p.input.Whole()}
	if c.row.stale(key) {
		text, caret := p.Input(key.w, bg)
		c.row.set(m, key, text, ansi.StringWidth(text))
		c.caret = caret
	}
	c.row.draw(buf, x, 0)
	m.caret = x + c.caret
}

// What the text in the field of an open palette is drawn from: the palette and its theme, the columns and surface of the field, the
// placeholder or the query with its caret, and whether it is all selected
type inputKey struct {
	p                  *Palette
	look               uint64
	w                  int
	bg                 color.Color
	placeholder, query string
	cursor             int
	whole              bool
}

// Text of the field of the open palette as last drawn, and the column of its caret
type laidInput struct {
	row   strip[inputKey]
	caret int
}

// Piece of text with its style
type span struct {
	text string
	st   uv.Style
}

func spansWidth(ss []span) int {
	w := 0
	for _, s := range ss {
		w += ansi.StringWidth(s.text)
	}
	return w
}

// Text at the right of the open field, the match count of a picker
func (m *Model) inputTail(p *Palette, bg color.Color) []span {
	if len(p.items) == 0 || p.Tally() == "" {
		return nil
	}
	return []span{{p.Tally(), uv.Style{Fg: m.theme.TextDim, Bg: bg}}}
}
