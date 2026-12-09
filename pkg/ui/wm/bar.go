package wm

import (
	"image/color"
	"maps"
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
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Signal is the state that a workspace or a waiting item reports. A later signal needs the user more urgently.
type Signal int

const (
	Idle Signal = iota
	Working
	Fresh
	Failed
	Blocked
)

// Lane is a space's state on its chip: its signal's mark and an optional short semantic label (e.g. project or folder).
type Lane struct {
	Signal Signal
	Label  string
}

// SpaceLabeler is optionally implemented by a workspace's focused card to provide a concise workspace chip label.
type SpaceLabeler interface {
	SpaceLabel() string
}

// Notice is an item that waits on the user. The field shows the notice until its action serves it.
type Notice struct {
	Text   string
	Signal Signal
	// More counts the items queued behind this notice
	More   int
	Action string
}

// SegmentStyle is the color role for a dial.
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

// Segment is a dial at the right of the bar, which fires its action when clicked. Key identifies the dial from frame to frame among the
// dials that share an action, and the app asks with it whether the bar left the dial out for want of room (BarHides).
type Segment struct {
	Text   string
	Style  SegmentStyle
	Action string
	Key    string
}

// Status is everything the app shows on the bar.
type Status struct {
	// Cards maps each card that reports a signal to that signal. A space chip flags the cards that wait on the user
	Cards  map[Card]Signal
	Notice Notice
	// Dials are least important first, dropped from the left when the bar runs out of room. A dropped dial with a key is reported to the app
	// (BarHides), which shows what it says elsewhere, so nothing leaves the screen without a place
	Dials []Segment
	// Sessions lists the active sessions in this terminal in start order. Hidden counts additional sessions that the bar does not list.
	// Open opens the session with the given key. More is the command that lists every session
	Sessions []Entry
	Hidden   int
	Open     func(key string) tea.Cmd
	More     string
}

// Entry is one active session on the bar: its key, title and signal, whether it is the front session, its family color index in start
// order, and the sessions started under it, which show as small marks after the entry.
type Entry struct {
	Key      string
	Title    string
	Signal   Signal
	Front    bool
	Family   int
	Children []Child
}

// Child is a session started under the session that an Entry shows.
type Child struct {
	Key      string
	Title    string
	Relation string
	Signal   Signal
	Front    bool
}

// sameEntries reports whether two entry lists show the same sessions.
func sameEntries(a, b []Entry) bool {
	return slices.EqualFunc(a, b, func(x, y Entry) bool {
		return x.Key == y.Key && x.Title == y.Title && x.Signal == y.Signal && x.Front == y.Front && x.Family == y.Family &&
			slices.Equal(x.Children, y.Children)
	})
}

// sessionSpot is a session part placed on the bar: an entry, a child's mark, the "+N" for folded children, or the single entry that
// represents every session. An entry and the parts after it for its children make one piece, which begins and ends with a blank cell.
type sessionSpot struct {
	x, w     int
	kind     barKind
	key      string
	family   int
	sibling  int
	relation string
	front    bool
	hidden   bool
	signal   Signal
	// text is the title, "+N" or "N sessions". A part that shows only its mark has no text.
	text string
	// lead is a blank before the mark: the blank that begins a piece, or the blank between an entry's title and its children's marks.
	// trail is the blank that ends a piece, after an entry's last part.
	lead, trail bool
	// lit marks the parts of the front session's piece, which takes the tint as one box.
	lit bool
}

// chip is one workspace's chip on the bar: its columns, the workspace and its index among the spaces, its lane and the pieces of its label.
type chip struct {
	x, w  int
	n     int
	ws    *Workspace
	lane  Lane
	parts []chipPart
}

// dial is a Segment placed on the bar at column x, w columns wide.
type dial struct {
	x, w int
	seg  Segment
}

// barKind identifies the kind of bar part under the pointer.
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
	barBell
)

// barSpot is the bar part under the pointer, with the index for its chip, dial or session part.
type barSpot struct {
	kind barKind
	i    int
}

// The bar follows a screen-wide window's top edge. It keeps edgeLead columns (edgeX) before its first piece and after its last piece, where
// an edge keeps its corner and one line cell. Every bar piece (a chip, the new chip, a session, the field, a dial or the bell) is a box
// that begins and ends with a blank cell, like every edge piece. The pieces of one group sit side by side: the chips and the new chip, the
// sessions, and the dials with the separator between every two. Two groups, the field and the bell among them, are barGap columns apart,
// where two edge pieces are edgeGap line cells apart. So the first piece's text starts where a left-side window's title text starts, with
// the active chip's notch and number over that window's notch and title, and the bell's text ends where a right-side window's close mark
// ends.
const (
	newChip = " + "
	// barGap is the number of blank columns between two groups of pieces on the bar.
	barGap = edgeGap
	// fieldMin is the field's least width before it hides.
	fieldMin = 8
	// fieldEase is the field's width while chips and dials still have room to give.
	fieldEase = 40
	// fieldMax is the field's width limit while it shows its own text, without a waiting item.
	fieldMax = 56
	// barTitleMax is the column limit for a session title on the top bar, keeping room for the centered search field and dials.
	barTitleMax = 40
	// sheetRows is the limit on the rows that the palette's sheet lists.
	sheetRows = 14
	// spinRate is the number of spinner frames per unit of flow phase.
	spinRate = 0.5
)

// chipRole is a chip label piece's role, which sets its weight and color.
type chipRole int

const (
	chipNumber chipRole = iota
	chipLabel
	chipMark
	chipClosing
	chipPad
	chipNotch
)

// chipPart is a chip label piece with its role.
type chipPart struct {
	text string
	role chipRole
}

// chipParts returns the pieces of a space's chip: a blank, the number, optional semantic label, the lane's mark, and a blank.
func (m *Model) chipParts(i int, l Lane) []chipPart {
	g := m.theme.Glyphs
	parts := []chipPart{{" ", chipPad}}
	if i == m.active {
		parts = append(parts, chipPart{g.Notch, chipNotch}, chipPart{" ", chipPad})
	}
	parts = append(parts, chipPart{strconv.Itoa(i + 1), chipNumber})
	if l.Label != "" {
		parts = append(parts, chipPart{" " + l.Label, chipLabel})
	}
	if mark := m.signalMark(l.Signal); mark != "" {
		parts = append(parts, chipPart{" " + mark, chipMark})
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

// signalMark returns the mark for a signal: the current spinner frame while working, and an empty string while idle.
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

// signalColor returns the paint color for a signal. A waiting approval beats with the urgency pulse.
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

// barStatus returns the status that the app reports for this frame, or an empty Status when the app has no report function.
func (m *Model) barStatus() Status {
	if m.report == nil {
		return Status{}
	}
	return m.report()
}

// barFit records the inputs that the last bar fit used: the width, the margin, the active space, the theme, the key and language
// versions, the spaces in order with each lane, the waiting item, the padded dials and the dial count that the app reported, the session
// entries and the hidden count, whether a palette is open in the field and the field width it wants, the bell width, and the fit kept
// from the previous frame.
type barFit struct {
	ok                           bool
	width, gap, active, reported int
	look, keys, lang             uint64
	spaces                       []*Workspace
	lanes, now                   []Lane
	notice                       Notice
	dials                        []Segment
	sessions                     []Entry
	hidden                       int
	docked                       bool
	want, bellW                  int
	shape                        barShape
}

// holds reports whether the current inputs and the kept fit match the inputs for the last fit. Otherwise it records the current inputs
// and returns false.
func (f *barFit) holds(m *Model, st Status, lanes map[*Workspace]Lane, dials []Segment) bool {
	f.now = f.now[:0]
	for _, ws := range m.spaces {
		f.now = append(f.now, lanes[ws])
	}
	want, docked, bellW := 0, m.docked(), m.bellActualWidth()
	if docked != nil {
		want = docked.Wants()
	}
	keys, words := m.keys.Version(), lang.Version()
	if f.ok && f.width == m.width && f.gap == m.edgeX() && f.active == m.active && f.reported == len(st.Dials) && f.look == m.look &&
		f.keys == keys && f.lang == words && f.notice == st.Notice && f.hidden == st.Hidden && f.docked == (docked != nil) && f.want == want && f.bellW == bellW && f.shape == m.barShape &&
		slices.Equal(f.spaces, m.spaces) && slices.Equal(f.lanes, f.now) && slices.Equal(f.dials, dials) && sameEntries(f.sessions, st.Sessions) {
		return true
	}
	f.ok, f.width, f.gap, f.active, f.reported, f.look, f.keys, f.lang = true, m.width, m.edgeX(), m.active, len(st.Dials), m.look, keys, words
	f.notice, f.hidden, f.docked, f.want, f.bellW, f.shape, f.sessions = st.Notice, st.Hidden, docked != nil, want, bellW, m.barShape, st.Sessions
	f.spaces, f.lanes, f.dials = append(f.spaces[:0], m.spaces...), append(f.lanes[:0], f.now...), append(f.dials[:0], dials...)
	return false
}

// barGate lists the bar's inputs besides the status: the status and layout change count, the width, the margin, the active space, the
// space count, the look, the keys, the language, the field width an open palette wants, the bell width, and the readout.
type barGate struct {
	ok                         bool
	gen                        uint64
	width, gap, active, spaces int
	look, keys, words          uint64
	want, bellW                int
	docked                     bool
	readout                    Segment
}

// barShape is the bar's fit: the kept dial count, the field width, the session folding level, the count of pieces removed past the dials,
// and the count of steps that gave room back.
type barShape struct {
	kept, field, sessions, cut, steps int
}

// barCut is what a fit removed past the dials: the sessions, the new chip, the chips for spaces outside lo to hi, and the bell.
type barCut struct {
	sessions, newChip, bell bool
	lo, hi                  int
}

// cutOf returns what a fit that removed cut pieces past the dials removed, in the order they go: the new chip, the other spaces' chips,
// the farthest from the active space first and the right one first between two as far, the bell, the active space's chip, and only last
// the compact session/hidden indicator so a session count stays visible even on ultra-narrow bars.
func (m *Model) cutOf(cut int) barCut {
	n := len(m.spaces)
	c := barCut{newChip: cut >= 1, bell: cut >= n+1, sessions: cut >= n+3, hi: n}
	active := min(max(m.active, 0), max(n-1, 0))
	for hidden := min(max(cut-1, 0), max(n-1, 0)); hidden > 0 && c.hi-c.lo > 1; hidden-- {
		if c.hi-1-active >= active-c.lo {
			c.hi--
		} else {
			c.lo++
		}
	}
	if cut >= n+2 {
		c.lo, c.hi = active, active
	}
	return c
}

// cut returns what the bar's fit removed past the dials.
func (m *Model) cut() barCut { return m.cutOf(m.barShape.cut) }

// layoutBar fits the chips, the sessions, the field, the dials and the bell's slot on the row after one of their inputs changed, and never
// on a frame without a change. The field narrows first and the mode dial leaves last.
func (m *Model) layoutBar() {
	want, docked := 0, m.docked()
	if docked != nil {
		want = docked.Wants()
	}
	reading, read := m.readoutDial()
	gate := barGate{ok: true, gen: m.barGen, width: m.width, gap: m.edgeX(), active: m.active, spaces: len(m.spaces), look: m.look,
		keys: m.keys.Version(), words: lang.Version(), want: want, bellW: m.bellActualWidth(), docked: docked != nil, readout: reading}
	if gate == m.barGate {
		return
	}
	m.barGate = gate
	st, lanes := m.withSheets(m.barStatus())
	m.notice, m.sessionOpen, m.sessionMore = st.Notice, st.Open, st.More
	dials := m.barDials[:0]
	// The developer readout is placed first so it drops before user-facing status dials when bar room is tight.
	if read {
		dials = append(dials, reading)
	}
	for _, d := range st.Dials {
		if d.Text != "" {
			dials = append(dials, d)
		}
	}
	m.barDials = dials
	dials = m.steadyDials(dials)
	if m.fitted.holds(m, st, lanes, dials) {
		return
	}
	shape := m.fitBar(m.width, lanes, dials, st.Sessions, st.Hidden)
	// The bar gives room back only once it fits with some to spare, so a clock or a counter growing a cell never makes it shuffle
	if shape.steps < m.barShape.steps {
		if loose := m.fitBar(m.width-barSlack, lanes, dials, st.Sessions, st.Hidden); loose.steps < m.barShape.steps {
			shape = loose
		} else {
			shape = m.barShape
			shape.kept = min(shape.kept, len(dials))
		}
	}
	m.barShape = shape
	m.placeChips(lanes)
	m.placeSessions(st.Sessions, st.Hidden, shape.sessions)
	kept := dials[len(dials)-shape.kept:]
	m.placeDials(kept)
	m.placeField(m.noticeField(shape, lanes, kept, st.Sessions, st.Hidden))
	m.hideDials(dials[:len(dials)-shape.kept])
}

// hideDials notes the dial keys that the fit left out. When the keys changed, every card with a top edge line is drawn again,
// because such a card shows the missing dials' facts on its edge or in its content.
func (m *Model) hideDials(left []Segment) {
	hidden := map[string]bool{}
	for _, d := range left {
		if d.Key != "" {
			hidden[d.Key] = true
		}
	}
	if maps.Equal(hidden, m.barHidden) {
		return
	}
	m.barHidden = hidden
	m.each(func(e *entry) {
		if _, lined := lineOf(e.card); lined {
			e.dirty = true
		}
	})
}

// BarHides reports whether the bar's last fit left out the dial with the key for want of room, so the app shows what it says elsewhere.
func (m *Model) BarHides(key string) bool { return m.barHidden[key] }

// noticeField returns the closed field's width in the shape: the shape's field, widened for a waiting item's words into the free columns.
// The shape is fitted with the resting field, so a waiting item never moves or folds another piece.
func (m *Model) noticeField(s barShape, lanes map[*Workspace]Lane, dials []Segment, sessions []Entry, hidden int) int {
	if s.field == 0 || m.docked() != nil {
		return s.field
	}
	free := m.width - m.barNeed(lanes, dials, sessions, hidden, s) - barGap
	return max(s.field, min(m.fieldWant(), free))
}

// BarChanged makes the bar fit again before the next frame. The app calls it after the bar status or the bar layout inputs change.
func (m *Model) BarChanged() {
	m.barGen++
	m.owed = true
}

// barSlack is the number of free columns that the bar needs before it gives room back.
const barSlack = 4

// dialKey identifies a dial from frame to frame: its action and its key, otherwise its style and its place counted from the right.
type dialKey struct {
	action, key string
	style       SegmentStyle
	from        int
}

// dialWidth records the maximum width for a dial while shown, its last text, that text padded to the maximum width, and the fit count
// that last saw the dial.
type dialWidth struct {
	w            int
	text, padded string
	seen         uint64
}

// steadyDials pads each dial to the maximum width it has had while shown, so a dial text that changes width never moves the pieces beside
// the dial. A dial with unchanged text keeps its padded text, so a frame does not pad it again. steadyDials forgets the widths for dials
// that this fit did not see.
func (m *Model) steadyDials(dials []Segment) []Segment {
	if m.dialWidths == nil {
		m.dialWidths = map[dialKey]dialWidth{}
	}
	m.dialGen++
	out := m.steadied[:0]
	for i, d := range dials {
		key := dialKey{action: d.Action, key: d.Key}
		if d.Action == "" && d.Key == "" {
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

// fitBar returns the bar's fit into width columns, giving room back in this order:
//  1. the field narrows, and the least important dials are removed, the last dial staying;
//  2. titles show only for the front session and the sessions waiting on the user, then titles hide for every session;
//  3. the field shrinks to its minimum width;
//  4. children fold into "+N", then the sessions fold into one entry that represents every session;
//  5. the field hides, and the last dial is removed;
//  6. the new-space chip goes, then the other spaces' chips, the farthest from the active space first;
//  7. the bell goes, then the sessions' entry, and last the active space's chip.
//
// So the sessions never all leave the bar while a less important piece shows. A piece is never cut, and every piece left keeps its blanks.
// The field is fitted without a waiting item's words, and noticeField fits those words into the remaining columns.
func (m *Model) fitBar(width int, lanes map[*Workspace]Lane, dials []Segment, sessions []Entry, hidden int) barShape {
	want := m.restingWant()
	floor := min(want, fieldEase)
	hasSessions := len(sessions) > 0 || hidden > 0
	var s barShape
	for {
		need := m.barNeed(lanes, dials, sessions, hidden, s)
		// The field takes what is left once barGap columns part it from the pieces before it. The gap after it, before the dials, is in need
		if rest := width - need - barGap; floor > 0 && rest >= floor {
			s.kept, s.field = len(dials), min(want, rest)
			return s
		}
		if floor == 0 && need <= width {
			s.kept, s.field = len(dials), 0
			return s
		}
		switch {
		case len(dials) > 1:
			dials = dials[1:]
		case hasSessions && s.sessions < sessionsMarks:
			s.sessions++
		case floor > fieldMin:
			floor = fieldMin
		case hasSessions && s.sessions < sessionsOne:
			s.sessions++
		case floor > 0:
			floor = 0
		case len(dials) > 0:
			dials = nil
		case s.cut < len(m.spaces):
			s.cut++
		case hasSessions && s.sessions < sessionsTiny:
			s.sessions++
		case s.cut < len(m.spaces)+3:
			s.cut++
		default:
			s.kept, s.field = len(dials), 0
			return s
		}
		s.steps++
	}
}

// The session folding levels set, in order, how far the bar folds its sessions while room runs out.
const (
	sessionsTitles = iota
	sessionsUrgent
	sessionsMarks
	sessionsFolded
	sessionsOne
	sessionsTiny
)

// barNeed returns the columns the shape's pieces take with the margins and barGap columns between two groups: the chips with the new
// chip, the sessions at their folding level, the dials and the bell's slot, less what the shape removed past the dials.
func (m *Model) barNeed(lanes map[*Workspace]Lane, dials []Segment, sessions []Entry, hidden int, s barShape) int {
	c := m.cutOf(s.cut)
	sum, groups := 0, 0
	group := func(w int) {
		if w > 0 {
			sum, groups = sum+w, groups+1
		}
	}
	left := 0
	for i := c.lo; i < c.hi; i++ {
		left += partsWidth(m.chipParts(i, lanes[m.spaces[i]]))
	}
	if !c.newChip {
		left += len(newChip)
	}
	group(left)
	if !c.sessions {
		group(spotsWidth(m.sessionSpots(sessions, hidden, s.sessions)))
	}
	group(m.dialsWidth(dials))
	if !c.bell {
		group(m.bellActualWidth())
	}
	return 2*m.edgeX() + sum + barGap*max(groups-1, 0)
}

// sessionSpots returns the sessions' parts on the bar at a folding level, without their columns: each entry with its mark and, at the
// levels that show it, its title, then its children's marks or their "+N▾", plus a hidden-sessions indicator when hidden > 0. At the
// narrowest levels it returns a single compact dropdown indicator ("N sessions▾" or "N▾") with the most urgent mark.
func (m *Model) sessionSpots(sessions []Entry, hidden, folded int) []sessionSpot {
	if len(sessions) == 0 && hidden <= 0 {
		return nil
	}
	if folded >= sessionsOne {
		urgent, n := Idle, max(hidden, 0)
		for _, e := range sessions {
			urgent, n = max(urgent, e.Signal), n+1+len(e.Children)
			for _, c := range e.Children {
				urgent = max(urgent, c.Signal)
			}
		}
		var text string
		switch {
		case folded >= sessionsTiny:
			if len(sessions) == 0 && hidden > 0 {
				text = "+" + strconv.Itoa(hidden) + "▾"
			} else {
				text = strconv.Itoa(n) + "▾"
			}
		case len(sessions) == 0 && hidden > 0:
			text = "+" + strconv.Itoa(hidden) + " hidden▾"
		default:
			text = lang.N(n, "%s session", "%s sessions", lang.Window().Number(n)) + "▾"
		}
		return []sessionSpot{m.sized(sessionSpot{kind: barMore, family: -1, signal: urgent, text: text, front: true, hidden: n > 1 || hidden > 0, lead: true, trail: true})}
	}
	var spots []sessionSpot
	for _, e := range sessions {
		familyLit := e.Front || slices.ContainsFunc(e.Children, func(c Child) bool { return c.Front })
		spot := sessionSpot{kind: barSession, key: e.Key, family: e.Family, front: e.Front, signal: e.Signal, lead: true,
			trail: len(e.Children) == 0, lit: familyLit}
		if folded == sessionsTitles || folded == sessionsUrgent && (e.Front || e.Signal == Blocked) {
			spot.text = m.barTitle(e.Title)
		}
		spots = append(spots, m.sized(spot))
		switch {
		case len(e.Children) == 0:
		case folded >= sessionsFolded:
			childUrgent, childFront := Idle, false
			for _, c := range e.Children {
				childUrgent = max(childUrgent, c.Signal)
				childFront = childFront || c.Front
			}
			spots = append(spots, m.sized(sessionSpot{kind: barMore, family: e.Family, signal: childUrgent, front: childFront, hidden: true,
				text: "+" + strconv.Itoa(len(e.Children)) + "▾", lead: true, trail: true, lit: familyLit}))
		default:
			for j, c := range e.Children {
				cspot := sessionSpot{kind: barChild, key: c.Key, family: e.Family, sibling: j, relation: c.Relation, front: c.Front,
					signal: c.Signal, lead: true, trail: j == len(e.Children)-1, lit: familyLit}
				if c.Front && (folded == sessionsTitles || folded == sessionsUrgent) {
					cspot.text = m.barTitle(c.Title)
				}
				spots = append(spots, m.sized(cspot))
			}
		}
	}
	if hidden > 0 {
		label := "+" + strconv.Itoa(hidden) + " hidden▾"
		if folded >= sessionsMarks {
			label = "+" + strconv.Itoa(hidden) + "▾"
		}
		spots = append(spots, m.sized(sessionSpot{kind: barMore, family: -1, front: len(sessions) == 0, hidden: true,
			text: label, lead: true, trail: true}))
	}
	return spots
}

// barTitle returns a session title sized for the top bar: whole words within barTitleMax columns, with the theme's ellipsis when
// shortened. A single first word wider than the budget shows whole so a word is never cut mid-word.
func (m *Model) barTitle(title string) string {
	title = strs.Line(title)
	if title == "" || ansi.StringWidth(title) <= barTitleMax {
		return title
	}
	ell := m.theme.Glyphs.Ellipsis
	budget := max(barTitleMax-ansi.StringWidth(ell), 1)
	var out strings.Builder
	used := 0
	for _, word := range strings.Fields(title) {
		w := ansi.StringWidth(word)
		if used > 0 && used+1+w > budget {
			break
		}
		if used > 0 {
			out.WriteByte(' ')
			used++
		}
		out.WriteString(word)
		used += w
	}
	trimmed := strings.TrimRight(out.String(), ",;:-")
	if trimmed == "" {
		trimmed = out.String()
	}
	if trimmed == "" {
		return title
	}
	return trimmed + ell
}

// sized returns the part with the columns it takes: its leading blank, its mark, a blank and its text where it has text, and its
// trailing blank.
func (m *Model) sized(s sessionSpot) sessionSpot {
	s.w = 0
	if s.kind != barMore || s.signal != Idle {
		s.w = ansi.StringWidth(m.sessionMark(s.kind, s.relation, s.signal, 0))
	}
	if s.text != "" {
		if s.w > 0 {
			s.w++
		}
		s.w += ansi.StringWidth(s.text)
	}
	if s.lead {
		s.w++
	}
	if s.trail {
		s.w++
	}
	return s
}

// sessionMark returns the mark for a session part: the spinner glyph for frame while it works, otherwise its signal mark. An idle parent
// uses a hollow ring and an idle child uses a distinct glyph by relation (fork/branch, subagent, spawned, or default note).
func (m *Model) sessionMark(kind barKind, relation string, s Signal, frame int) string {
	g := m.theme.Glyphs
	switch {
	case s == Working && len(g.Spinner) > 0:
		return g.Spinner[frame%len(g.Spinner)]
	case s != Idle:
		return m.signalMark(s)
	case kind == barChild:
		switch relation {
		case "fork", "branch":
			return g.Fork
		case "subagent":
			return g.Child
		case "spawned":
			return g.Bullet
		default:
			return g.Note
		}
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

// placeSessions lays the sessions out barGap columns after the new chip, and none when the fit removed them.
func (m *Model) placeSessions(sessions []Entry, hidden, folded int) {
	m.sessions = m.sessions[:0]
	if m.cut().sessions {
		return
	}
	m.sessions = m.sessionSpots(sessions, hidden, folded)
	x := m.newEnd() + barGap
	for i := range m.sessions {
		m.sessions[i].x = x
		x += m.sessions[i].w
	}
}

// newEnd returns the column right after the new chip, the chips' end when the fit removed it.
func (m *Model) newEnd() int {
	if m.cut().newChip {
		return m.chipsEnd()
	}
	return m.chipsEnd() + len(newChip)
}

// sessionsEnd returns the column right after the sessions, after the new chip when there are none.
func (m *Model) sessionsEnd() int {
	if n := len(m.sessions); n > 0 {
		return m.sessions[n-1].x + m.sessions[n-1].w
	}
	return m.newEnd()
}

// placeChips lays out the chips the fit keeps from the bar's margin and points the highlight at the active chip, or at nothing when the
// fit removed it.
func (m *Model) placeChips(lanes map[*Workspace]Lane) {
	m.chips = m.chips[:0]
	x := m.edgeX()
	c := m.cut()
	lit := false
	for i := c.lo; i < c.hi; i++ {
		ws := m.spaces[i]
		l := lanes[ws]
		parts := m.chipParts(i, l)
		w := partsWidth(parts)
		m.chips = append(m.chips, chip{x: x, w: w, n: i, ws: ws, lane: l, parts: parts})
		if i == m.active {
			m.chipX.Set(float64(x))
			m.chipW.Set(float64(w))
			lit = true
		}
		x += w
	}
	if !lit {
		m.chipW.Set(0)
	}
	if m.motion == 0 {
		m.chipX.Snap()
		m.chipW.Snap()
	}
}

// dialSep returns the separator glyph that sits between two dials' blanks.
func (m *Model) dialSep() string { return m.theme.Glyphs.Sep }

// dialW returns the columns a dial takes: its text with a blank at each end.
func dialW(s Segment) int { return 1 + ansi.StringWidth(s.Text) + 1 }

// dialsWidth returns the columns the dials take side by side, the separator between every two of them.
func (m *Model) dialsWidth(segs []Segment) int {
	w := 0
	for i, s := range segs {
		if i > 0 {
			w += ansi.StringWidth(m.dialSep())
		}
		w += dialW(s)
	}
	return w
}

// placeDials lays the dials out so the last ends barGap columns before the bell's slot.
func (m *Model) placeDials(segs []Segment) {
	m.dials = m.dials[:0]
	sep := ansi.StringWidth(m.dialSep())
	x := m.bellSlotX() - barGap - m.dialsWidth(segs)
	for i, s := range segs {
		if i > 0 {
			x += sep
		}
		w := dialW(s)
		m.dials = append(m.dials, dial{x: x, w: w, seg: s})
		x += w
	}
}

// placeField centers the closed field on the screen, with an odd leftover column on the right, then slides it just far enough to keep it
// barGap columns from the pieces beside it. While a palette types into it, openField places the field instead.
func (m *Model) placeField(fw int) {
	x, w := m.width/2, fw
	switch {
	case m.docked() != nil:
		x, w = m.openField()
	case fw > 0:
		lo := m.sessionsEnd() + barGap
		hi := m.bellSlotX() - barGap - fw
		if len(m.dials) > 0 {
			hi = m.dials[0].x - barGap - fw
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

// openField returns the field's column and width while a palette types into it: 60 percent of the bar's width, more where the palette's
// rows need more to show whole and the bar has the columns, centered on the screen with an odd leftover column going to the right. The
// palette's sheet hangs under it in a frame one column wider at each side, so the open field's footprint takes those columns too, and they
// stay within the edgeX columns the bar keeps at each end.
func (m *Model) openField() (int, int) {
	want := max(m.width*3/5, 44)
	if p := m.docked(); p != nil {
		want = max(want, p.Wants()+2*m.insetX())
	}
	w := max(min(want, m.width-2*m.edgeX()-2), 1)
	return (m.width - w) / 2, w
}

// openPad returns the blank columns at each end of the open field: a frame's inset, so the search mark sits in the sheet's mark column
// under it and the typed text starts in the sheet's lead column, over the titles it finds.
func (m *Model) openPad() int { return m.insetX() }

// underField reports whether a palette types into the field and the bar columns from x0 to x1 reach the open field's footprint or the
// barGap columns beside it. The open field hides what it would cut through.
func (m *Model) underField(x0, x1 int) bool {
	if m.docked() == nil {
		return false
	}
	fx, fw := m.openField()
	return x0 < fx+fw+1+barGap && x1 > fx-1-barGap
}

// fieldBox returns the column and width for painting the field this frame, between its caps.
func (m *Model) fieldBox() (int, int) {
	return int(math.Round(m.fieldX.Pos)), int(math.Round(m.fieldW.Pos))
}

// docked returns the palette open as the overlay, which types into the field, or nil when no palette is open.
func (m *Model) docked() *Palette {
	if m.overlay == nil {
		return nil
	}
	p, _ := m.overlay.card.(*Palette)
	return p
}

// fieldText is what a closed field shows: the mark and its tint, the words, the queued count and the key.
type fieldText struct {
	mark  string
	tint  color.Color
	words string
	more  string
	key   string
	// keyTint is the key color. The key uses tint when keyTint is unset
	keyTint color.Color
}

// fieldWords caches the closed field words, count and key, with the waiting item and the key and language versions that produced them.
type fieldWords struct {
	ok          bool
	notice      Notice
	keys, words uint64
	text, more  string
	key         string
}

// closedField returns what the closed field shows: the waiting item that the app raised, otherwise the empty palette field with the key
// that opens the palette. The mark and tint follow the current spinner frame and pulse. closedField rebuilds the words, count and key
// only after the item, the keys or the language changed.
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

// fieldWant returns the columns the closed field wants: a blank, its mark, any words after a blank, the count after a blank, the key
// render.ColumnGap columns after them, and a blank. Its own text stays within fieldMax, and a waiting item's words take what they need, so
// they show whole wherever the bar has the columns, since the field never cuts them. paintField shows the words and the key together in a
// field this wide.
func (m *Model) fieldWant() int {
	ft := m.closedField()
	w := 1 + ansi.StringWidth(ft.mark) + 1
	if ww := ansi.StringWidth(ft.words); ww > 0 {
		w += 1 + ww
	}
	if ft.more != "" {
		w += 1 + ansi.StringWidth(ft.more)
	}
	if ft.key != "" {
		w += render.ColumnGap + ansi.StringWidth(ft.key)
	}
	if m.notice.Text != "" {
		return max(w, fieldMin)
	}
	return min(max(w, fieldMin), fieldMax)
}

// restingWant returns the columns the closed field wants without a waiting item, counted like fieldWant: a blank, the search mark,
// the palette's key render.ColumnGap columns after it, and a blank, within its bounds. paintField shows the key in a field this wide.
func (m *Model) restingWant() int {
	w := 1 + ansi.StringWidth(m.theme.Glyphs.Search) + 1
	if key := m.keys.Display("palette"); key != "" {
		w += render.ColumnGap + ansi.StringWidth(key)
	}
	return min(max(w, fieldMin), fieldMax)
}

// barAt returns the bar part under column x, checking the field first because it paints over the rest while open. The open field's
// footprint includes one column at each side, over the sides of the sheet under it.
func (m *Model) barAt(x int) barSpot {
	fx, fw := m.fieldBox()
	lo, hi := fx, fx+fw
	if m.docked() != nil {
		lo, hi = fx-1, fx+fw+1
	}
	if fw >= 3 && x >= lo && x < hi {
		return barSpot{kind: barField}
	}
	// Pieces hidden by the open field do not answer clicks. The bell answers in its box, not in the rest of its slot
	if bx, bw := m.bellBox(); x >= bx && x < bx+bw && !m.underField(bx, bx+bw) {
		return barSpot{kind: barBell}
	}
	for i, d := range m.dials {
		if x >= d.x && x < d.x+d.w && !m.underField(d.x, d.x+d.w) {
			return barSpot{kind: barDial, i: i}
		}
	}
	if end := m.chipsEnd(); !m.cut().newChip && x >= end && x < end+len(newChip) && !m.underField(end, end+len(newChip)) {
		return barSpot{kind: barNew}
	}
	for i, s := range m.sessions {
		if x >= s.x && x < s.x+s.w && !m.underField(s.x, s.x+s.w) {
			return barSpot{kind: s.kind, i: i}
		}
	}
	for _, c := range m.chips {
		if x < c.x || x >= c.x+c.w || m.underField(c.x, c.x+c.w) {
			continue
		}
		if c.n == m.active && len(m.spaces) > 1 && x == c.x+c.w-2 {
			return barSpot{kind: barClose, i: c.n}
		}
		return barSpot{kind: barChip, i: c.n}
	}
	return barSpot{}
}

// chipsEnd returns the column right after the last chip, where the new chip starts.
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

// styleColor returns the foreground color for a dial style.
func (m *Model) styleColor(s SegmentStyle) color.Color { return segmentColor(m.theme, s) }

// segmentColor returns the foreground color that a theme uses for a color role.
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

// chipInks has the chip colors for this frame, mixed once for every chip cell: the highlight wash, the raised surface under the pointer
// and the urgent chip beat.
type chipInks struct {
	tint, raised, beat color.Color
}

// chipColors mixes the chip colors for this frame.
func (m *Model) chipColors() chipInks {
	t := m.theme
	return chipInks{tint: m.chipTint(), raised: theme.Mix(t.Bg, t.Steel, 0.4), beat: theme.Mix(t.TextDim, t.Pulse, m.beat())}
}

// chipStyle returns a chip piece's style: lit on the highlight, pulsing when urgent and raised under the pointer.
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
	case chipLabel:
		if !ws.urgent && !hot {
			st.Fg = t.TextDim
		}
	case chipMark:
		st.Attrs |= uv.AttrBold
		st.Fg = m.signalColor(c.lane.Signal)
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

// chipTint returns the active chip background: a faint ice wash, or the steel color for a plain theme that cannot blend colors.
func (m *Model) chipTint() color.Color {
	t := m.theme
	if t.Plain {
		return t.Steel
	}
	return theme.Mix(t.Bg, t.Ice, 0.12)
}

// write writes s one grapheme per cell from column x, styles each cell by its column, and returns the column after the text.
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

// flat returns a style function that gives every cell the same style.
func flat(st uv.Style) func(int) uv.Style { return func(int) uv.Style { return st } }

// paintBar draws the chips with the gliding highlight, the new chip and the sessions, the dials and the bell at the right, then the field
// over them. An open field hides the pieces it would cut through rather than leaving parts of them beside it.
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
	if !m.underField(hx, hx+hw) {
		for x := max(hx, 0); x < hx+hw && x < m.width; x++ {
			m.put(buf, x, 0, " ", uv.Style{Bg: inks.tint})
		}
	}
	for _, c := range m.chips {
		if m.underField(c.x, c.x+c.w) {
			continue
		}
		x := c.x
		for _, p := range c.parts {
			x = m.write(buf, x, 0, p.text, func(cx int) uv.Style { return m.chipStyle(c.n, c, p.role, cx >= hx && cx < hx+hw, inks) })
		}
	}
	newFg, newBg := t.TextDim, t.Bg
	if m.hot.kind == barNew {
		newFg, newBg = t.Bg, t.Accent
	}
	if end := m.chipsEnd(); !m.cut().newChip && !m.underField(end, end+len(newChip)) {
		m.write(buf, end, 0, newChip, flat(uv.Style{Fg: newFg, Bg: newBg, Attrs: uv.AttrBold}))
	}
	m.paintSessions(buf, inks)
	m.paintDials(buf)
	m.paintBell(buf)
	m.paintField(buf)
}

func sameColor(a, b color.Color) bool {
	if a == nil || b == nil {
		return a == b
	}
	r1, g1, b1, a1 := a.RGBA()
	r2, g2, b2, a2 := b.RGBA()
	return r1 == r2 && g1 == g2 && b1 == b2 && a1 == a2
}

// familyColor returns the color for session family i, picked in start order from the theme accent colors.
func (m *Model) familyColor(i int) color.Color {
	t := m.theme
	colors := []color.Color{
		t.Accent,
		t.Ice,
		t.Alive,
		t.Pulse,
		theme.Mix(t.Accent, t.Ice, 0.5),
		theme.Mix(t.Ice, t.Alive, 0.5),
	}
	return colors[max(i, 0)%len(colors)]
}

// childColor derives a distinct colour for a child session from its parent family colour, relation, and sibling index so parent, children
// by relation, and siblings never collide by mixing a colour with itself.
func (m *Model) childColor(family color.Color, relation string, sibling int) color.Color {
	t := m.theme
	var primary, fallback color.Color
	switch relation {
	case "subagent":
		primary, fallback = t.Ice, t.Pulse
	case "fork", "branch":
		primary, fallback = t.Alive, t.Accent
	case "spawned":
		primary, fallback = t.Accent, t.Ice
	default:
		primary, fallback = t.Pulse, t.Ice
	}
	target := primary
	if sameColor(family, target) {
		target = fallback
	}
	c := theme.Mix(family, target, 0.45)
	switch sibling % 4 {
	case 1:
		c = theme.Mix(c, t.Text, 0.25)
	case 2:
		c = theme.Mix(c, t.SteelBright, 0.28)
	case 3:
		alt := t.Pulse
		if sameColor(c, alt) {
			alt = t.TextDim
		}
		c = theme.Mix(c, alt, 0.25)
	}
	return c
}

// paintSessions draws the sessions: each mark in its signal's colour, or in its family/child colour while idle, each title in its
// family/child colour, and the front session's piece tinted with its blanks. Hidden indicators stand out in both themed and plain modes.
func (m *Model) paintSessions(buf screen, inks chipInks) {
	t := m.theme
	frame := 0
	if g := t.Glyphs.Spinner; len(g) > 0 {
		frame = int(m.phase*spinRate) % len(g)
	}
	// A piece starts after the part that ends the previous piece
	hotPiece, piece := -1, 0
	for i, s := range m.sessions {
		if i > 0 && m.sessions[i-1].trail {
			piece = i
		}
		if m.hot == (barSpot{kind: s.kind, i: i}) {
			hotPiece = piece
		}
	}
	piece = 0
	for i, s := range m.sessions {
		if i > 0 && m.sessions[i-1].trail {
			piece = i
		}
		if m.underField(s.x, s.x+s.w) {
			continue
		}
		hot := m.hot == (barSpot{kind: s.kind, i: i})
		globalMore := s.kind == barMore && s.family < 0
		x := s.x
		bg := t.Bg
		family := m.familyColor(s.family)
		if globalMore {
			family = t.Accent
		}
		plainHidden := t.Plain && s.hidden
		switch {
		case piece == hotPiece:
			if !t.Plain {
				bg = inks.raised
			}
		case s.hidden && !t.Plain:
			if globalMore {
				bg = theme.Mix(t.Bg, t.Accent, 0.24)
			} else {
				bg = theme.Mix(t.Bg, family, 0.22)
			}
		case plainHidden:
			bg = t.Steel
		case s.lit:
			bg = inks.tint
		}
		padStyle := uv.Style{Fg: t.Text, Bg: bg}
		if plainHidden {
			padStyle.Attrs |= uv.AttrReverse | uv.AttrBold
		}
		if s.lead {
			x = m.write(buf, x, 0, " ", flat(padStyle))
		}
		if s.trail {
			m.write(buf, s.x+s.w-1, 0, " ", flat(padStyle))
		}
		roleColor := family
		if s.kind == barChild {
			roleColor = m.childColor(family, s.relation, s.sibling)
		}
		text := uv.Style{Fg: roleColor, Bg: bg}
		if s.front || s.hidden || hot {
			text.Attrs |= uv.AttrBold
		}
		if plainHidden {
			text.Attrs |= uv.AttrReverse
		}
		if s.front {
			if t.Plain {
				text.Fg = t.Text
			} else {
				text.Fg = theme.Mix(roleColor, t.Text, 0.55)
			}
		}
		if hot {
			text.Fg = t.Text
		}
		mark := ""
		if s.kind != barMore || s.signal != Idle {
			mark = m.sessionMark(s.kind, s.relation, s.signal, frame)
		}
		if mark != "" {
			tint := m.signalColor(s.signal)
			if s.signal == Idle {
				tint = roleColor
			}
			if hot && s.signal == Idle {
				tint = t.Text
			}
			markStyle := uv.Style{Fg: tint, Bg: bg, Attrs: uv.AttrBold}
			if plainHidden {
				markStyle.Attrs |= uv.AttrReverse
			}
			x = m.write(buf, x, 0, mark, flat(markStyle))
			if s.text != "" {
				x = m.write(buf, x, 0, " ", flat(padStyle))
			}
		}
		if (globalMore && s.front) || s.hidden || hot {
			text.Fg = t.Text
		}
		m.write(buf, x, 0, s.text, flat(text))
	}
}

// paintDials draws the dials, each with a blank at each end and the separator between every two, raising the one under the pointer with
// its blanks when it has an action. An open field hides the dials it would cut through.
func (m *Model) paintDials(buf screen) {
	t := m.theme
	sep := m.dialSep()
	sw := ansi.StringWidth(sep)
	for i, d := range m.dials {
		if m.underField(d.x-sw, d.x+d.w) {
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
		x := m.write(buf, d.x, 0, " ", flat(st))
		x = m.write(buf, x, 0, d.seg.Text, flat(st))
		m.write(buf, x, 0, " ", flat(st))
	}
}

// fieldBg returns the field surface color, tinted by a waiting item and raised under the pointer while the field is closed.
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

// paintField draws the field: the palette's input while a palette types into it, otherwise a waiting item or the way into the commands.
// The closed field is a piece with a blank cell at each end. Its key ends at the right blank and shows whenever the field has the columns
// that fieldWant and restingWant count: the mark, a blank, the words, the count after a blank, render.ColumnGap columns and the key. The
// words and the count show whole or not at all, so a narrower field drops the key while they fit without it, and otherwise shows the key
// while it leaves fieldMin columns before it. The open field keeps openPad columns at each end.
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
	if p := m.docked(); p != nil {
		pad := m.openPad()
		m.paintInput(buf, p, fx+pad, min(fx+fw-pad, m.width), bg)
		return
	}
	left, right := fx+1, min(fx+fw-1, m.width)
	ft := m.closedField()
	more := 0
	if ft.more != "" {
		more = 1 + ansi.StringWidth(ft.more)
	}
	// body is the columns before the key's gap: the mark, any words after a blank, and the count after a blank
	body := ansi.StringWidth(ft.mark) + more
	if ww := ansi.StringWidth(ft.words); ww > 0 {
		body += 1 + ww
	}
	room, kw := right-left, ansi.StringWidth(ft.key)
	if kw > 0 && (room >= kw+render.ColumnGap+body || room < body && room >= kw+render.ColumnGap+fieldMin) {
		keyTint := ft.keyTint
		if keyTint == nil {
			keyTint = ft.tint
		}
		m.write(buf, right-kw, 0, ft.key, flat(uv.Style{Fg: keyTint, Bg: bg}))
		right -= kw + render.ColumnGap
	}
	if left+ansi.StringWidth(ft.mark) > right {
		return
	}
	x := m.write(buf, left, 0, ft.mark, flat(uv.Style{Fg: ft.tint, Bg: bg, Attrs: uv.AttrBold}))
	wordsFg := t.Text
	if m.notice.Text == "" {
		wordsFg = t.TextDim
	}
	// The words show whole after a blank or not at all, and the count after them, or after the mark without them
	if ww := ansi.StringWidth(ft.words); ww > 0 && x+1+ww+more <= right {
		x = m.write(buf, x+1, 0, ft.words, flat(uv.Style{Fg: wordsFg, Bg: bg}))
	}
	if more > 0 && x+more <= right {
		m.write(buf, x+1, 0, ft.more, flat(uv.Style{Fg: t.TextDim, Bg: bg}))
	}
}

// paintInput draws the open palette's query between left and right, with the search mark at left in the sheet's mark column, the query
// from the sheet's lead column, and the match count ending at right, and places the caret. openField sizes the open field for the bar and
// the palette's rows, not for the count, so the count shows only while fieldMin columns for the query and render.ColumnGap columns stay
// before it. A field too narrow for the mark stays empty.
func (m *Model) paintInput(buf screen, p *Palette, left, right int, bg color.Color) {
	t := m.theme
	// A field too narrow for the mark between its blanks shows nothing, and no caret
	if left+ansi.StringWidth(t.Glyphs.Search) > right {
		return
	}
	x := max(m.write(buf, left, 0, t.Glyphs.Search, flat(uv.Style{Fg: t.Accent, Bg: bg}))+1, left+space.Lead)
	tail := m.inputTail(p, bg)
	if tw := spansWidth(tail); tw > 0 && right-x >= tw+render.ColumnGap+fieldMin {
		tx := right - tw
		for _, s := range tail {
			tx = m.write(buf, tx, 0, s.text, flat(s.st))
		}
		right -= tw + render.ColumnGap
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

// inputKey lists the inputs for drawing the open palette field.
type inputKey struct {
	p      *Palette
	look   uint64
	w      int
	bg     color.Color
	query  string
	cursor int
	whole  bool
}

// laidInput caches the open palette field as last drawn, and the caret column.
type laidInput struct {
	row   strip[inputKey]
	caret int
}

// span is a piece of text with its style.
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

// inputTail returns the text for the right end of the open field, which is the picker match count.
func (m *Model) inputTail(p *Palette, bg color.Color) []span {
	if len(p.items) == 0 || p.Tally() == "" {
		return nil
	}
	return []span{{p.Tally(), uv.Style{Fg: m.theme.TextDim, Bg: bg}}}
}
