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

// Signal represents the urgency state reported by a workspace or waiting notice, ordered from least to most urgent.
type Signal int

const (
	Idle Signal = iota
	Working
	Fresh
	Failed
	Blocked
)

// Lane describes a workspace chip state: its signal icon and an optional short semantic label (such as project or directory).
type Lane struct {
	Signal Signal
	Label  string
}

// SpaceLabeler provides a concise workspace chip label from the focused card.
type SpaceLabeler interface {
	SpaceLabel() string
}

// Notice is a pending item shown in the bar search field until its action resolves it.
type Notice struct {
	Text   string
	Signal Signal
	// More counts additional queued items behind this notice.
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

// Segment is a clickable dial on the right side of the bar. Key distinguishes dials sharing an action across frames and lets the app
// query BarHides.
type Segment struct {
	Text   string
	Style  SegmentStyle
	Action string
	Key    string
}

// Status is everything the app shows on the bar.
type Status struct {
	// Cards maps each reporting card to its signal; workspace chips flag blocked cards.
	Cards  map[Card]Signal
	Notice Notice
	// Dials are ordered from least to most important and dropped from the left when space runs short; dropped keyed dials are reported via
	// BarHides.
	Dials []Segment
	// Sessions lists active sessions in start order; Hidden counts unlisted sessions, Open opens a session by key, and More invokes the full
	// session list command.
	Sessions []Entry
	Hidden   int
	Open     func(key string) tea.Cmd
	More     string
}

// Entry represents an active session on the bar, including its key, title, signal, active flag, family color index, and child sessions.
type Entry struct {
	Key      string
	Title    string
	Signal   Signal
	Front    bool
	Family   int
	Children []Child
}

// Child represents a child session nested under an Entry.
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

// sessionSpot is a positioned session segment on the bar (parent, child icon, folded "+N", or compact summary), padded with leading and
// trailing spaces.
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
	// text is the title, "+N", or "N sessions"; empty when only the icon is shown.
	text string
	// lead adds a leading space before the icon; trail adds a trailing space after the final part of a session group.
	lead, trail bool
	// lit highlights the active session group as a single tinted box.
	lit bool
}

// chip is a positioned workspace chip on the bar with its workspace index, lane state, and styled label parts.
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

// barKind identifies the bar element under the pointer.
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

// barSpot identifies the bar element under the pointer and its slice index.
type barSpot struct {
	kind barKind
	i    int
}

// Bar layout matches a full-width window top border with edgeLead padding at both ends and barGap columns between groups. Each bar
// element has one leading and trailing space, aligning the active chip notch with a left-side window title.
const (
	newChip = " + "
	// barGap is the blank column spacing between adjacent bar groups.
	barGap = edgeGap
	// fieldMin is the minimum search field width before hiding.
	fieldMin = 8
	// fieldEase is the preferred search field width before shrinking.
	fieldEase = 40
	// fieldMax is the maximum search field width when no notice is active.
	fieldMax = 56
	// barTitleMax is the column limit for a session title on the top bar, keeping room for the centered search field and dials.
	barTitleMax = 40
	// sheetRows caps the number of visible palette rows.
	sheetRows = 14
	// spinRate is the number of spinner frames per unit of flow phase.
	spinRate = 0.5
)

// chipRole identifies a chip label segment's visual role.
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

// chipParts builds the styled parts of a workspace chip: padding, optional notch, index, label, signal icon, and close glyph.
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

// signalMark returns the icon for a signal, cycling spinner frames when Working and returning "" when Idle.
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

// signalColor returns the color for a signal, pulsing Blocked notices.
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

// barStatus fetches the current bar Status from the report callback, or returns an empty Status if unset.
func (m *Model) barStatus() Status {
	if m.report == nil {
		return Status{}
	}
	return m.report()
}

// barFit caches the inputs and resulting barShape from the previous bar layout pass.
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

// holds reports whether the bar layout inputs match the cached pass; otherwise it updates the cache and returns false.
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

// barGate caches non-status bar inputs to short-circuit layoutBar when nothing changed.
type barGate struct {
	ok                         bool
	gen                        uint64
	width, gap, active, spaces int
	look, keys, words          uint64
	want, bellW                int
	docked                     bool
	readout                    Segment
	labels                     string
}

// barShape describes how the bar fits: retained dial count, field width, session folding level, cut level, shrink steps, and domain.
type barShape struct {
	kept, field, sessions, cut, steps int
	dials, spaces                     int
	hasSessions                       bool
}

// barCut records which bar elements beyond dials are hidden: sessions, new-space button, bell, and workspace chips outside [lo, hi).
type barCut struct {
	sessions, newChip, bell bool
	lo, hi                  int
}

// cutOf maps a cut level to hidden bar elements in order: new chip, distant workspace chips, bell, active chip, and compact sessions.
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

// cut returns the hidden elements for the current barShape.
func (m *Model) cut() barCut { return m.cutOf(m.barShape.cut) }

// spaceLabels concatenates per-workspace chip labels for barGate invalidation.
func (m *Model) spaceLabels() string {
	if len(m.spaces) == 0 {
		return ""
	}
	ell := m.theme.Glyphs.Ellipsis
	if len(m.spaces) == 1 {
		return spaceLabelOf(m.spaces[0], ell)
	}
	var b strings.Builder
	for i, ws := range m.spaces {
		if i > 0 {
			b.WriteByte(0)
		}
		b.WriteString(spaceLabelOf(ws, ell))
	}
	return b.String()
}

// layoutBar recomputes bar element positions when any input changes.
func (m *Model) layoutBar() {
	want, docked := 0, m.docked()
	if docked != nil {
		want = docked.Wants()
	}
	reading, read := m.readoutDial()
	gate := barGate{ok: true, gen: m.barGen, width: m.width, gap: m.edgeX(), active: m.active, spaces: len(m.spaces), look: m.look,
		keys: m.keys.Version(), words: lang.Version(), want: want, bellW: m.bellActualWidth(), docked: docked != nil, readout: reading,
		labels: m.spaceLabels()}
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
	// Add hysteresis before expanding back within the same structural domain so single-cell counter updates do not jitter the bar.
	sameDomain := shape.dials == m.barShape.dials && shape.spaces == m.barShape.spaces && shape.hasSessions == m.barShape.hasSessions
	if sameDomain && shape.steps < m.barShape.steps {
		if loose := m.fitBar(max(m.width-barSlack, 0), lanes, dials, st.Sessions, st.Hidden); loose.steps < m.barShape.steps {
			shape = loose
		} else {
			need := m.barNeed(lanes, dials[len(dials)-m.barShape.kept:], st.Sessions, st.Hidden, m.barShape)
			if m.barShape.field > 0 {
				need += barGap + m.barShape.field
			}
			if need <= m.width {
				shape = m.barShape
			}
		}
	}
	m.barShape = shape
	m.fitted.shape = shape
	m.placeChips(lanes)
	m.placeSessions(st.Sessions, st.Hidden, shape.sessions)
	kept := dials[len(dials)-shape.kept:]
	m.placeDials(kept)
	m.placeField(m.noticeField(shape, lanes, kept, st.Sessions, st.Hidden))
	m.hideDials(dials[:len(dials)-shape.kept])
}

// hideDials updates barHidden with dropped dial keys and dirties lined cards when the hidden set changes.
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

// BarHides reports whether the dial with the given key was dropped from the bar due to insufficient width.
func (m *Model) BarHides(key string) bool { return m.barHidden[key] }

// noticeField expands the closed search field into spare bar columns to fit an active notice without displacing other elements.
func (m *Model) noticeField(s barShape, lanes map[*Workspace]Lane, dials []Segment, sessions []Entry, hidden int) int {
	if s.field == 0 || m.docked() != nil {
		return s.field
	}
	free := m.width - m.barNeed(lanes, dials, sessions, hidden, s) - barGap
	return max(s.field, min(m.fieldWant(), free))
}

// BarChanged invalidates the bar layout cache so the next frame recomputes it.
func (m *Model) BarChanged() {
	m.barGen++
	m.owed = true
}

// barSlack is the hysteresis margin in columns before the bar expands again.
const barSlack = 4

// dialKey uniquely identifies a dial across frames by action and key, or by style and right-hand offset.
type dialKey struct {
	action, key string
	style       SegmentStyle
	from        int
}

// dialWidth tracks the peak width of a visible dial so its padded string prevents adjacent items from shifting.
type dialWidth struct {
	w            int
	text, padded string
	seen         uint64
}

// steadyDials right-pads each dial to its peak seen width to avoid layout jitter and prunes unseen dials.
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
			if tw > was.w || tw+barSlack < was.w {
				was.w = tw
			}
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

// fitBar shrinks bar elements in priority order to fit width:
//  1. Narrow the field to fieldEase and drop low-priority dials (keeping the last dial).
//  2. Fold session titles to active/blocked only, then icons only.
//  3. Shrink the field to fieldMin, fold child sessions to "+N", then to one summary item.
//  4. Hide the field and drop the final dial.
//  5. Drop the new-space chip, distant workspace chips, compact sessions, bell, and active chip.
func (m *Model) fitBar(width int, lanes map[*Workspace]Lane, dials []Segment, sessions []Entry, hidden int) barShape {
	want := m.restingWant()
	floor := min(want, fieldEase)
	hasSessions := len(sessions) > 0 || hidden > 0
	s := barShape{dials: len(dials), spaces: len(m.spaces), hasSessions: hasSessions}
	for {
		need := m.barNeed(lanes, dials, sessions, hidden, s)
		// Reserve barGap before the field; the trailing gap before dials is already included in need.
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

// Session folding levels in order of increasing compression.
const (
	sessionsTitles = iota
	sessionsUrgent
	sessionsMarks
	sessionsFolded
	sessionsOne
	sessionsTiny
)

// barNeed returns the total columns required by visible bar groups, margins, and gaps for a shape.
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

// sessionSpots builds bar session items for the given folding level, collapsing to a summary dropdown at narrow widths.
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

// barTitle truncates a session title on word boundaries within barTitleMax columns, keeping an oversized first word intact.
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

// sized computes the column width of a sessionSpot including its icon, text, and padding.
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

// sessionMark returns the icon for a session item based on its signal, spinner frame, and child relation.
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

// placeSessions positions session items barGap columns past the left chip group (or at edgeX when no chips are shown) unless hidden.
func (m *Model) placeSessions(sessions []Entry, hidden, folded int) {
	m.sessions = m.sessions[:0]
	c := m.cut()
	if c.sessions {
		return
	}
	m.sessions = m.sessionSpots(sessions, hidden, folded)
	x := m.edgeX()
	if !(c.lo == c.hi && c.newChip) {
		x = m.newEnd() + barGap
	}
	for i := range m.sessions {
		m.sessions[i].x = x
		x += m.sessions[i].w
	}
}

// newEnd returns the column immediately after the new-space button, or chipsEnd when hidden.
func (m *Model) newEnd() int {
	if m.cut().newChip {
		return m.chipsEnd()
	}
	return m.chipsEnd() + len(newChip)
}

// sessionsEnd returns the column immediately after the sessions, or newEnd when empty.
func (m *Model) sessionsEnd() int {
	if n := len(m.sessions); n > 0 {
		return m.sessions[n-1].x + m.sessions[n-1].w
	}
	return m.newEnd()
}

// placeChips positions visible workspace chips and animates the active chip highlight.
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

// dialSep returns the separator glyph rendered between adjacent dials.
func (m *Model) dialSep() string { return m.theme.Glyphs.Sep }

// dialW returns the column width of a dial including one-cell side padding.
func dialW(s Segment) int { return 1 + ansi.StringWidth(s.Text) + 1 }

// dialsWidth returns the combined width of segs including separators.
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

// placeDials positions dials right-aligned before the notification bell slot.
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

// placeField centers the search field on the bar, clamping within barGap of neighboring groups, or delegates to openField when a palette
// is active.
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

// openField computes the centered column and width of the active palette input, sized to fit palette rows within edge margins.
func (m *Model) openField() (int, int) {
	want := max(m.width*3/5, 44)
	if p := m.docked(); p != nil {
		want = max(want, p.Wants()+2*m.insetX())
	}
	w := max(min(want, m.width-2*m.edgeX()-2), 1)
	return (m.width - w) / 2, w
}

// openPad returns the horizontal padding inside the open palette field to align with the sheet below.
func (m *Model) openPad() int { return m.insetX() }

// underField reports whether columns [x0, x1) overlap the active palette input or its adjacent barGap margin.
func (m *Model) underField(x0, x1 int) bool {
	if m.docked() == nil {
		return false
	}
	fx, fw := m.openField()
	return x0 < fx+fw+1+barGap && x1 > fx-1-barGap
}

// fieldBox returns the rounded column and width of the search field for the current frame.
func (m *Model) fieldBox() (int, int) {
	return int(math.Round(m.fieldX.Pos)), int(math.Round(m.fieldW.Pos))
}

// docked returns the open Palette overlay docked into the bar field, or nil.
func (m *Model) docked() *Palette {
	if m.overlay == nil {
		return nil
	}
	p, _ := m.overlay.card.(*Palette)
	return p
}

// fieldText stores the styled parts of the closed bar search field.
type fieldText struct {
	mark  string
	tint  color.Color
	words string
	more  string
	key   string
	// keyTint overrides the keybinding color; defaults to tint when nil.
	keyTint color.Color
}

// fieldWords caches formatted text and keybindings for the closed search field.
type fieldWords struct {
	ok          bool
	notice      Notice
	keys, words uint64
	text, more  string
	key         string
}

// closedField returns the closed search field content for the active notice or resting palette hint.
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

// fieldWant returns the desired width of the closed search field, expanding past fieldMax for active notices.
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

// restingWant returns the desired width of the closed search field when no notice is active.
func (m *Model) restingWant() int {
	w := 1 + ansi.StringWidth(m.theme.Glyphs.Search) + 1
	if key := m.keys.Display("palette"); key != "" {
		w += render.ColumnGap + ansi.StringWidth(key)
	}
	return min(max(w, fieldMin), fieldMax)
}

// barAt returns the bar element at column x, checking the active palette field first.
func (m *Model) barAt(x int) barSpot {
	fx, fw := m.fieldBox()
	lo, hi := fx, fx+fw
	if m.docked() != nil {
		lo, hi = fx-1, fx+fw+1
	}
	if fw >= 3 && x >= lo && x < hi {
		return barSpot{kind: barField}
	}
	// Ignore items covered by the open field; match the bell only inside its actual box.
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

// chipsEnd returns the column immediately after the last visible workspace chip.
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

// segmentColor maps a SegmentStyle role to a theme foreground color.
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

// chipInks stores precomputed chip colors for the current frame.
type chipInks struct {
	tint, raised, beat color.Color
}

// chipColors computes chip colors for this frame.
func (m *Model) chipColors() chipInks {
	t := m.theme
	return chipInks{tint: m.chipTint(), raised: theme.Mix(t.Bg, t.Steel, 0.4), beat: theme.Mix(t.TextDim, t.Pulse, m.beat())}
}

// chipStyle returns the cell style for a workspace chip part.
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

// chipTint returns the active chip background color.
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

// paintBar renders the top bar: workspace chips, sessions, dials, bell, and search field.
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

// childColor derives a distinct color for a child session from its parent family color, relation, and sibling index.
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

// paintSessions renders session items and child indicators with signal, family, and hover styling.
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

// paintDials renders the right-side dials and separators unless hidden by the open search field.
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

// fieldBg returns the search field background color, tinted for active notices or pointer hover.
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

// paintField renders either the active palette input or the closed notice/search field.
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
	// body is the width of the icon, notice text, and queue count before the keybinding gap.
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
	// Draw notice text only if it fits completely; otherwise show only the icon and count.
	if ww := ansi.StringWidth(ft.words); ww > 0 && x+1+ww+more <= right {
		x = m.write(buf, x+1, 0, ft.words, flat(uv.Style{Fg: wordsFg, Bg: bg}))
	}
	if more > 0 && x+more <= right {
		m.write(buf, x+1, 0, ft.more, flat(uv.Style{Fg: t.TextDim, Bg: bg}))
	}
}

// paintInput renders the open palette query, match tally, and cursor position between left and right.
func (m *Model) paintInput(buf screen, p *Palette, left, right int, bg color.Color) {
	t := m.theme
	// Skip rendering when the field is too narrow for the search icon.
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

// inputKey caches the inputs for rendering the open palette field.
type inputKey struct {
	p      *Palette
	look   uint64
	w      int
	bg     color.Color
	query  string
	cursor int
	whole  bool
}

// laidInput caches the rendered open palette input strip and caret column.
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

// inputTail returns the match count span rendered at the right end of the open palette field.
func (m *Model) inputTail(p *Palette, bg color.Color) []span {
	if len(p.items) == 0 || p.Tally() == "" {
		return nil
	}
	return []span{{p.Tally(), uv.Style{Fg: m.theme.TextDim, Bg: bg}}}
}
