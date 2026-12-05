package wm

import (
	"image/color"
	"math"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/anim"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// What a workspace or a waiting item reports, later signals needing the user more
type Signal int

const (
	Idle Signal = iota
	Working
	Fresh
	Failed
	Blocked
)

// State of one space as its chip shows it
type Lane struct {
	Signal Signal
	// Text after the signal mark, such as "waiting"
	Detail string
}

// Item waiting on the user, shown in the field until its action serves it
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

// Everything the app shows on the bar
type Status struct {
	// Signal of each card that reports one. The chip of a space flags the cards that wait on the user
	Cards  map[Card]Signal
	Notice Notice
	// Least important first, dropped from the left when the bar runs out of room
	Dials []Segment
	// Ongoing sessions of this terminal, in order of start. Open opens the one with the key. More names the command that lists them all
	Sessions []Entry
	Open     func(key string) tea.Cmd
	More     string
}

// One ongoing session on the bar: its key, its title, its mark, whether it is the session in front, the colour of its family by order of
// start, and the sessions started under it, each a small mark after it
type Entry struct {
	Key      string
	Title    string
	Signal   Signal
	Front    bool
	Family   int
	Children []Child
}

// Session started under the session of an entry
type Child struct {
	Key    string
	Signal Signal
}

// Whether two lists of entries show the same
func sameEntries(a, b []Entry) bool {
	return slices.EqualFunc(a, b, func(x, y Entry) bool {
		return x.Key == y.Key && x.Title == y.Title && x.Signal == y.Signal && x.Front == y.Front && x.Family == y.Family &&
			slices.Equal(x.Children, y.Children)
	})
}

// Session part placed on the bar: an entry, the mark of a child, the "+N" of folded children, or the one entry standing for all
type sessionSpot struct {
	x, w   int
	kind   barKind
	key    string
	family int
	front  bool
	signal Signal
	// Title, "+N" or "N sessions". Empty for a mark alone
	text string
	// A blank stands before it
	gap bool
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
	barSession
	barChild
	barMore
)

// Bar part under the pointer with the index of its chip, dial or session part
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

// Role of one piece of a chip label, each painted in its own weight and color
type chipRole int

const (
	chipNumber chipRole = iota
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

// Chip pieces of a space at a level, the notch leading the active one and a close mark when several are open. Level 1 drops the detail
func (m *Model) chipParts(i int, l Lane, level int) []chipPart {
	g := m.theme.Glyphs
	lead := chipPart{" ", chipPad}
	if i == m.active {
		lead = chipPart{g.Notch, chipNotch}
	}
	parts := []chipPart{lead, {strconv.Itoa(i + 1), chipNumber}}
	if mark := m.signalMark(l.Signal); mark != "" {
		parts = append(parts, chipPart{" " + mark, chipMark})
	}
	if detail := strs.Line(l.Detail); level == 0 && detail != "" {
		parts = append(parts, chipPart{" " + ansi.Truncate(detail, detailCols, ellipsis), chipDetail})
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
	spaces                       []*Workspace
	lanes, now                   []Lane
	notice                       Notice
	dials                        []Segment
	sessions                     []Entry
	docked                       bool
	want                         int
	shape                        barShape
}

// Reports whether the bar was last fitted from what it would be fitted from now, the fit it kept included, otherwise takes what it is
// fitted from now as what it was fitted from
func (f *barFit) holds(m *Model, st Status, lanes map[*Workspace]Lane, dials []Segment) bool {
	f.now = f.now[:0]
	for _, ws := range m.spaces {
		f.now = append(f.now, lanes[ws])
	}
	want, docked := 0, m.docked()
	if docked != nil {
		want = docked.Wants()
	}
	keys, words := m.keys.Version(), lang.Version()
	if f.ok && f.width == m.width && f.gap == m.edgeX() && f.active == m.active && f.reported == len(st.Dials) && f.look == m.look &&
		f.keys == keys && f.lang == words && f.notice == st.Notice && f.docked == (docked != nil) && f.want == want && f.shape == m.barShape &&
		slices.Equal(f.spaces, m.spaces) && slices.Equal(f.lanes, f.now) && slices.Equal(f.dials, dials) && sameEntries(f.sessions, st.Sessions) {
		return true
	}
	f.ok, f.width, f.gap, f.active, f.reported, f.look, f.keys, f.lang = true, m.width, m.edgeX(), m.active, len(st.Dials), m.look, keys, words
	f.notice, f.docked, f.want, f.shape, f.sessions = st.Notice, docked != nil, want, m.barShape, st.Sessions
	f.spaces, f.lanes, f.dials = append(f.spaces[:0], m.spaces...), append(f.lanes[:0], f.now...), append(f.dials[:0], dials...)
	return false
}

// barGate lists the bar's inputs besides the status: the status and layout change count, the width, the margin, the active space, the
// space count, the look, the keys, the language, the field width an open palette wants, and the readout.
type barGate struct {
	ok                         bool
	gen                        uint64
	width, gap, active, spaces int
	look, keys, words          uint64
	want                       int
	docked                     bool
	readout                    Segment
}

// How the bar is fitted: the level of the chips, the dials kept, the width of the field, the level of the sessions, and how many steps of
// giving room back that took
type barShape struct {
	level, kept, field, sessions, steps int
}

// Fits chips, sessions, field and dials on the row once something they are fitted from changed, never on a frame where nothing did: the
// field narrows first and the mode dial leaves last
func (m *Model) layoutBar() {
	want, docked := 0, m.docked()
	if docked != nil {
		want = docked.Wants()
	}
	reading, read := m.readoutDial()
	gate := barGate{ok: true, gen: m.barGen, width: m.width, gap: m.edgeX(), active: m.active, spaces: len(m.spaces), look: m.look,
		keys: m.keys.Version(), words: lang.Version(), want: want, docked: docked != nil, readout: reading}
	if gate == m.barGate {
		return
	}
	m.barGate = gate
	st, lanes := m.withSheets(m.barStatus())
	m.notice, m.sessionOpen, m.sessionMore = st.Notice, st.Open, st.More
	dials := m.barDials[:0]
	for _, d := range st.Dials {
		if d.Text != "" {
			dials = append(dials, d)
		}
	}
	// The readout is the last dial, which the bar keeps longest
	if read {
		dials = append(dials, reading)
	}
	m.barDials = dials
	dials = m.steadyDials(dials)
	if m.fitted.holds(m, st, lanes, dials) {
		return
	}
	shape := m.fitBar(m.width, lanes, dials, st.Sessions)
	// The bar gives room back only once it fits with some to spare, so a clock or a counter growing a cell never makes it shuffle
	if shape.steps < m.barShape.steps {
		if loose := m.fitBar(m.width-barSlack, lanes, dials, st.Sessions); loose.steps < m.barShape.steps {
			shape = loose
		} else {
			shape = m.barShape
			shape.kept = min(shape.kept, len(dials))
		}
	}
	m.barShape = shape
	m.placeChips(shape.level, lanes)
	m.placeSessions(st.Sessions, shape.sessions)
	m.placeDials(dials[len(dials)-shape.kept:])
	m.placeField(shape.field)
}

// Has the bar fitted again before the next frame, its status or what it lays out having changed
func (m *Model) BarChanged() {
	m.barGen++
	m.owed = true
}

// Columns the bar keeps free before it gives room back
const barSlack = 4

// What tells a dial from the others from frame to frame: its action, otherwise its style and its place counted from the right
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

// How the bar fits into width columns, giving room back in this order: the field narrows, the chips drop their details, the least
// important dials go, titles show only for the session in front and those waiting on the user, then for none, the field shrinks to its
// least, children fold into "+N", the sessions fold into one entry, the field hides, the last dial goes. No title is ever cut
func (m *Model) fitBar(width int, lanes map[*Workspace]Lane, dials []Segment, sessions []Entry) barShape {
	want := m.fieldWant()
	floor := min(want, fieldEase)
	var s barShape
	for {
		need := m.barNeed(s.level, lanes, dials, sessions, s.sessions)
		if rest := width - need - barGap - 2; floor > 0 && rest >= floor {
			s.kept, s.field = len(dials), min(want, rest)
			return s
		}
		if floor == 0 && need <= width {
			s.kept, s.field = len(dials), 0
			return s
		}
		switch {
		case s.level == 0:
			s.level = 1
		case len(dials) > 1:
			dials = dials[1:]
		case len(sessions) > 0 && s.sessions < sessionsMarks:
			s.sessions++
		case floor > fieldMin:
			floor = fieldMin
		case len(sessions) > 0 && s.sessions < sessionsOne:
			s.sessions++
		case floor > 0:
			floor = 0
		case len(dials) > 0:
			dials = nil
		default:
			s.kept, s.field = len(dials), 0
			return s
		}
		s.steps++
	}
}

// Levels the sessions on the bar fold to as room runs out
const (
	sessionsTitles = iota
	sessionsUrgent
	sessionsMarks
	sessionsFolded
	sessionsOne
)

// Columns the chips at a level, the sessions at theirs and the dials take with the margins and the new chip
func (m *Model) barNeed(level int, lanes map[*Workspace]Lane, dials []Segment, sessions []Entry, folded int) int {
	need := 2*m.edgeX() + len(newChip)
	for i, ws := range m.spaces {
		need += partsWidth(m.chipParts(i, lanes[ws], level))
	}
	if sw := spotsWidth(m.sessionSpots(sessions, folded)); sw > 0 {
		need += barGap + sw
	}
	if dw := m.dialsWidth(dials); dw > 0 {
		need += barGap + dw
	}
	return need
}

// Parts the sessions take on the bar at a level of folding, without their columns: each entry with its mark and, where the level gives it,
// its title, then the marks of its children or their "+N". Or one entry "N sessions" carrying the most urgent mark
func (m *Model) sessionSpots(sessions []Entry, folded int) []sessionSpot {
	if len(sessions) == 0 {
		return nil
	}
	if folded == sessionsOne {
		urgent, n := Idle, 0
		for _, e := range sessions {
			urgent, n = max(urgent, e.Signal), n+1+len(e.Children)
			for _, c := range e.Children {
				urgent = max(urgent, c.Signal)
			}
		}
		text := lang.N(n, "%s session", "%s sessions", lang.Window().Number(n))
		return []sessionSpot{m.sized(sessionSpot{kind: barMore, signal: urgent, text: text, front: true})}
	}
	var spots []sessionSpot
	for i, e := range sessions {
		spot := sessionSpot{kind: barSession, key: e.Key, family: e.Family, front: e.Front, signal: e.Signal, gap: i > 0}
		if folded == sessionsTitles || folded == sessionsUrgent && (e.Front || e.Signal == Blocked) {
			spot.text = strs.Line(e.Title)
		}
		spots = append(spots, m.sized(spot))
		switch {
		case len(e.Children) == 0:
		case folded >= sessionsFolded:
			spots = append(spots, m.sized(sessionSpot{kind: barMore, family: e.Family, text: "+" + strconv.Itoa(len(e.Children)), gap: true}))
		default:
			for j, c := range e.Children {
				spots = append(spots, m.sized(sessionSpot{kind: barChild, key: c.Key, family: e.Family, signal: c.Signal, gap: j == 0}))
			}
		}
	}
	return spots
}

// The part with the columns it takes: a blank before it where it has one, its mark, and a blank and its text where it has text
func (m *Model) sized(s sessionSpot) sessionSpot {
	if s.kind != barMore || s.signal != Idle {
		s.w = ansi.StringWidth(m.sessionMark(s.kind, s.signal, 0))
	}
	if s.text != "" {
		if s.w > 0 {
			s.w++
		}
		s.w += ansi.StringWidth(s.text)
	}
	if s.gap {
		s.w++
	}
	return s
}

// Mark of a session part: the spinner frame of the moment while it works, otherwise the mark of its signal. An idle entry a hollow ring and
// an idle child a small dot
func (m *Model) sessionMark(kind barKind, s Signal, frame int) string {
	g := m.theme.Glyphs
	switch {
	case s == Working && len(g.Spinner) > 0:
		return g.Spinner[frame%len(g.Spinner)]
	case s != Idle:
		return m.signalMark(s)
	case kind == barChild:
		return g.Note
	}
	return g.Hollow
}

func spotsWidth(spots []sessionSpot) int {
	w := 0
	for _, s := range spots {
		w += s.w
	}
	return w
}

// Lays the sessions out after the new chip
func (m *Model) placeSessions(sessions []Entry, folded int) {
	m.sessions = m.sessionSpots(sessions, folded)
	x := m.chipsEnd() + len(newChip) + barGap
	for i := range m.sessions {
		m.sessions[i].x = x
		x += m.sessions[i].w
	}
}

// Column right after the sessions, the new chip's when there are none
func (m *Model) sessionsEnd() int {
	if n := len(m.sessions); n > 0 {
		return m.sessions[n-1].x + m.sessions[n-1].w
	}
	return m.chipsEnd() + len(newChip)
}

// Lays the chips out from the stage margin and points the highlight at the active one
func (m *Model) placeChips(level int, lanes map[*Workspace]Lane) {
	m.chips = m.chips[:0]
	x := m.edgeX()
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
	x := m.width - m.edgeX() - m.dialsWidth(segs)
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
		lo := m.sessionsEnd() + barGap + 1
		hi := m.width - m.edgeX() - 1 - fw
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
		want = max(want, p.Wants()+2*m.insetX())
	}
	w := max(min(want, m.width-2*m.edgeX()-2), 1)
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

// Waiting item the app raised, otherwise the empty field of the palette with the key that opens it. Its mark and tint follow the moment,
// the spinner and the pulse. Its words, count and key are made again only once the item, the keys or the language changed
func (m *Model) closedField() fieldText {
	t := m.theme
	n := m.notice
	c := &m.fieldWords
	if keys, words := m.keys.Version(), lang.Version(); !c.ok || c.notice != n || c.keys != keys || c.words != words {
		c.ok, c.notice, c.keys, c.words, c.more = true, n, keys, words, ""
		if n.Text != "" {
			c.text, c.key = strs.Line(n.Text), m.keys.Reach(n.Action)
			if n.More > 0 {
				c.more = "+" + strconv.Itoa(n.More)
			}
		} else {
			c.text, c.key = "", m.keys.Display("palette")
		}
	}
	if n.Text != "" {
		return fieldText{mark: m.signalMark(n.Signal), tint: m.signalColor(n.Signal), words: c.text, more: c.more, key: c.key}
	}
	return fieldText{mark: t.Glyphs.Search, tint: t.Accent, words: c.text, key: c.key, keyTint: t.TextDim}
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
	for i, s := range m.sessions {
		if x >= s.x && x < s.x+s.w {
			return barSpot{kind: s.kind, i: i}
		}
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
	return m.edgeX()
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
// pointer and the beat of an urgent chip
type chipInks struct {
	tint, raised, beat color.Color
}

// Colors the chips are painted in this frame
func (m *Model) chipColors() chipInks {
	t := m.theme
	return chipInks{tint: m.chipTint(), raised: theme.Mix(t.Bg, t.Steel, 0.4), beat: theme.Mix(t.TextDim, t.Pulse, m.beat())}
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
	m.paintSessions(buf, inks)
	m.paintDials(buf)
	m.paintField(buf)
}

// Colour of a family of sessions, by its order of start, from the theme's accent colours
func (m *Model) familyColor(i int) color.Color {
	t := m.theme
	colors := []color.Color{t.Accent, t.Ice, t.Alive, theme.Mix(t.Accent, t.Ice, 0.5), theme.Mix(t.Ice, t.Alive, 0.5)}
	return colors[max(i, 0)%len(colors)]
}

// Draws the sessions: each mark in the colour of its signal, or of its family while idle, each title in the colour of its family, the
// session in front raised, and the part under the pointer raised too
func (m *Model) paintSessions(buf screen, inks chipInks) {
	t := m.theme
	frame := 0
	if g := t.Glyphs.Spinner; len(g) > 0 {
		frame = int(m.phase*spinRate) % len(g)
	}
	for i, s := range m.sessions {
		x := s.x
		bg := t.Bg
		switch {
		case m.hot == (barSpot{kind: s.kind, i: i}):
			if !t.Plain {
				bg = inks.raised
			}
		case s.front && s.kind == barSession:
			bg = inks.tint
		}
		if s.gap {
			x = m.write(buf, x, 0, " ", flat(uv.Style{Bg: t.Bg}))
		}
		family := m.familyColor(s.family)
		text := uv.Style{Fg: family, Bg: bg}
		if s.front {
			text.Attrs |= uv.AttrBold
		}
		mark := ""
		if s.kind != barMore || s.signal != Idle {
			mark = m.sessionMark(s.kind, s.signal, frame)
		}
		if mark != "" {
			tint := m.signalColor(s.signal)
			if s.signal == Idle {
				tint = family
			}
			x = m.write(buf, x, 0, mark, flat(uv.Style{Fg: tint, Bg: bg, Attrs: uv.AttrBold}))
			if s.text != "" {
				x = m.write(buf, x, 0, " ", flat(uv.Style{Bg: bg}))
			}
		}
		if s.kind == barMore && s.family == 0 && s.front {
			text.Fg = t.Text
		}
		m.write(buf, x, 0, s.text, flat(text))
	}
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
	x = m.write(buf, x, 0, ansi.Truncate(ft.words, max(right-x-more, 0), ellipsis), flat(uv.Style{Fg: wordsFg, Bg: bg}))
	if more > 0 && x+more <= right {
		m.write(buf, x+1, 0, ft.more, flat(uv.Style{Fg: t.TextDim, Bg: bg}))
	}
}

// Draws the query of the open palette with its match count or prompt keys and places the caret
func (m *Model) paintInput(buf screen, p *Palette, left, right int, bg color.Color) {
	t := m.theme
	x := m.write(buf, left, 0, t.Glyphs.Search, flat(uv.Style{Fg: t.Accent, Bg: bg})) + 1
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
	key := inputKey{p: p, look: p.look, w: right - x, bg: bg, query: p.Query(), cursor: p.input.Cursor(), whole: p.input.Whole()}
	if c.row.stale(key) {
		text, caret := p.Input(key.w, bg)
		c.row.set(m, key, text, ansi.StringWidth(text))
		c.caret = caret
	}
	c.row.draw(buf, x, 0)
	m.caret = x + c.caret
}

// inputKey lists what the open palette's field is drawn from.
type inputKey struct {
	p      *Palette
	look   uint64
	w      int
	bg     color.Color
	query  string
	cursor int
	whole  bool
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
