package wm

import (
	"image/color"
	"math"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/nickheyer/icebath/v2/pkg/ui/anim"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

const (
	barHeight     = 1
	popShare      = 0.08
	closeShare    = 0.06
	originShare   = 0.4
	decodeTime    = 0.35
	flowSpeed     = 16.0
	nudgeImpulse  = 90.0
	doubleClick   = 350 * time.Millisecond
	fastSpring    = 18.0
	pulseSpeed    = 0.35
	contentDim    = 0.3
	backdropDim   = 0.45
	slideFade     = 0.55
	maxFloatPile  = 8
	maxToasts     = 2
	cascadeSpeed  = 6.0
	cascadeTail   = 6.0
	cascadeBreath = 0.85
	gripReach     = 5.0
	compactRows   = 24
	// maxShades caps cached shaded colors before clearing.
	maxShades = 1 << 16
)

// grab tracks an active window title-bar drag.
type grab struct {
	e      *entry
	dx, dy int
	x, y   int
	moved  bool
}

// resizer tracks an active window border resize drag.
type resizer struct {
	e     *entry
	edge  region
	other *entry
	split *node
}

// Model is the window manager: it tiles cards per workspace, floats dialogs, animates transitions, and routes input.
type Model struct {
	// groups counts created tab groups for unique key generation.
	groups  int
	theme   theme.Theme
	clock   anim.Clock
	spaces  []*Workspace
	active  int
	leaving *Workspace
	overlay *entry
	// covered stacks Sticky overlays hidden beneath newer overlays.
	covered []*entry
	parting *entry
	veil    anim.Value
	// mouse is the active terminal mouse tracking mode.
	mouse tea.MouseMode
	// pointer stores the last reported screen coordinates and timestamp.
	pointer struct {
		x, y int
		at   time.Time
	}
	// readout supplies optional trailing dial text and severity level.
	readout func() (string, Level)
	// toasts lists active and dismissing toasts oldest-first; toastHot tracks hover; toastWake/toastDue manage expiration ticks.
	toasts    []*toast
	toastHot  *toast
	toastWake time.Time
	toastDue  bool
	// notes stores notification history oldest-first; notesRev tracks mutations; silenced suppresses toasts; tray manages the tray UI.
	notes    []*note
	notesRev uint64
	silenced bool
	tray     trayState
	sel      *selection
	grab     *grab
	resizer  *resizer
	held     *entry
	// pointed tracks the currently hovered card or sheet for Hoverer exit notifications.
	pointed   *entry
	hover     *entry
	hoverEdge region
	hoverX    int
	hoverY    int
	hintHot   string
	hot       barSpot
	// commandSource supplies application-defined commands.
	commandSource func() []Command
	keys          *keys.Map
	// kittyKeys indicates terminal support for Kitty keyboard disambiguation.
	kittyKeys bool
	// leader manages leader-key mode state and key sheet rendering.
	leader    leaderState
	recent    []string
	empty     []string
	hold      int
	report    func() Status
	notice    Notice
	dials     []dial
	motion    float64
	cascade   bool
	ratio     float64
	mode      Mode
	main      int
	hoverGrip bool
	width     int
	height    int
	blurred   bool
	focusSeen bool
	resting   bool
	// idle counts consecutive non-moving frames; moved records whether the previous frame animated.
	idle      int
	moved     bool
	phase     float64
	tick      int
	nextID    int
	title     string
	status    *tea.ProgramStatus
	now       func() time.Time
	lastClick time.Time
	clickID   int
	chipX     anim.Value
	chipW     anim.Value
	chips     []chip
	fieldX    anim.Value
	fieldW    anim.Value
	caret     int
	// rings caches border color gradients by perimeter length; stillRing stores a single solid border color.
	rings     map[int][]color.Color
	flowing   bool
	stillRing []color.Color
	glyphs    map[string]uv.Cell
	card      screen
	buf       screen
	// look increments on theme/keymap changes; row is a scratch buffer for parsing styled strips.
	look uint64
	row  screen
	// lines stores view lines during incremental redraw.
	lines []string
	// mirror enables RTL mirroring; keepers tracks Ordered rects; rtl caches RTL row reordering.
	mirror  bool
	keepers []Box
	rtl     rtlRows
	// composed increments on every rendered frame.
	composed uint64
	// printed caches rendered ANSI rows; emptied caches empty-stage layout.
	printed printed
	emptied laidEmpty
	// faded and dimmed cache card dim and backdrop veil color lookups.
	faded, dimmed shadeCache
	// marks and below track banded image spans; veiled records active backdrop dim.
	marks, below []bool
	veiled       float64
	// over caches occluding frames during selection rendering.
	over []Box
	// view caches the last rendered tea.View; unmoved and owed track whether the current message mutated visible state.
	view    tea.View
	viewed  bool
	unmoved bool
	owed    bool
	// fitted, typed, and fieldWords cache bar layout and search field state.
	fitted     barFit
	typed      laidInput
	fieldWords fieldWords
	// builtins caches manager built-in commands.
	builtins []Command
	// lastSel and lastSelAt cache the most recent copied selection.
	lastSel   string
	lastSelAt time.Time
	// barShape, dialWidths, and dialGen track bar layout hysteresis and dial width padding.
	barShape   barShape
	dialWidths map[dialKey]dialWidth
	dialGen    uint64
	// barGen and barGate track bar layout invalidation.
	barGen   uint64
	barGate  barGate
	barWheel struct {
		dir      int
		acc      int
		last     time.Time
		switched time.Time
	}
	// sessions, sessionOpen, and sessionMore store active bar session spots and handlers.
	sessions    []sessionSpot
	sessionOpen func(key string) tea.Cmd
	sessionMore string
	// barDials, steadied, and barHidden store bar dials and dropped dial keys.
	barDials, steadied []Segment
	barHidden          map[string]bool
	// sheetLanes and sheetNote cache workspace lanes and unfocused sheet notice text.
	sheetLanes map[*Workspace]Lane
	sheetNote  sheetNote
	// reshaped tracks layout/focus changes since the last Reshaped check.
	reshaped bool
	// direct skips rendering the composed uv.Buffer into ANSI text when the host reads Composed() cell lines directly.
	direct bool
}

// Option configures a Model at creation.
type Option func(*Model)

// WithTheme sets the initial theme.
func WithTheme(t theme.Theme) Option {
	return func(m *Model) { m.SetTheme(t) }
}

// WithWindowTitle sets the terminal window title.
func WithWindowTitle(title string) Option {
	return func(m *Model) { m.title = title }
}

// WithKeys sets the initial keymap.
func WithKeys(km *keys.Map) Option {
	return func(m *Model) { m.SetKeys(km) }
}

// New creates a Model with the Blackwall theme and a 60/12 FPS animation clock.
func New(opts ...Option) *Model {
	m := &Model{
		clock:  anim.NewClock(60, 12),
		motion: 1,
		ratio:  defaultRatio,
		main:   1,
		now:    time.Now,
		keys:   keys.Default(),
		empty:  []string{"palette", keys.LeaderID},
		chipX:  fast(0),
		chipW:  fast(0),
		fieldX: fast(0),
		fieldW: fast(0),
		caret:  -1,
		veil:   anim.NewValueWith(0, anim.Gentle),
		mouse:  tea.MouseModeCellMotion,
		rings:  map[int][]color.Color{},
		glyphs: map[string]uv.Cell{},
		mirror: true,
	}
	m.tray.fade = fast(0)
	m.tray.frame.decode = 1
	m.SetTheme(theme.Blackwall())
	for _, o := range opts {
		o(m)
	}
	return m
}

// Init starts the frame clock.
func (m *Model) Init() tea.Cmd { return m.wake() }

// Update handles animations, input events, focus changes, and ticks.
func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	// Assume visible mutation unless the handler sets unmoved=true.
	m.unmoved = false
	defer m.owe()
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.SetSize(msg.Width, msg.Height)
		return m, m.wake()
	case anim.FrameMsg:
		frame, ok := m.clock.Accept(msg)
		if !ok {
			// Ignore stale frame ticks superseded by a newer schedule.
			m.unmoved = true
			return m, nil
		}
		before := m.flow()
		moving := m.Advance(frame.DT)
		due := m.takeToastTick()
		// Require two consecutive non-moving frames so springs settling onto their targets still render.
		still := !moving && !m.moved
		m.moved = moving
		m.idle++
		if moving {
			m.idle = 0
		}
		// Mark unmoved when idle, no Waker is active, and flow state is unchanged.
		if still && !m.awake() {
			if now := m.flow(); !now.live && now == before {
				m.unmoved = true
			}
		}
		if m.idle > 1 && m.canRest() {
			m.resting = true
			return m, due
		}
		return m, tea.Batch(m.clock.Next(moving), due)
	case tea.KeyPressMsg:
		return m, m.after(m.handleKey(msg))
	case tea.KeyReleaseMsg, tea.PasteMsg, tea.PasteStartMsg, tea.PasteEndMsg:
		return m, m.after(m.sendFocused(msg))
	case tea.MouseMsg:
		cmd := m.handleMouse(msg)
		// Skip redraw on bare pointer motion when nothing reacts and no busy indicator is active.
		if m.unmoved && !m.flow().busy {
			return m, cmd
		}
		return m, m.after(cmd)
	case tea.FocusMsg:
		m.blurred, m.focusSeen = false, true
		// Mark notifications seen when regaining focus while the tray is open.
		if m.tray.on {
			m.seeAll()
		}
		return m, tea.Batch(m.sendFocused(msg), m.wake())
	case tea.BlurMsg:
		m.blurred, m.focusSeen = true, true
		// Clear pointer state on blur so hovered toasts resume.
		m.pointer.at = time.Time{}
		cmd := m.sendFocused(msg)
		if m.hoverToasts() {
			cmd = tea.Batch(cmd, m.armToasts())
		}
		return m, cmd
	case tea.KeyboardEnhancementsMsg:
		m.kittyKeys = msg.SupportsKeyDisambiguation()
		m.keys.SetShiftApart(m.kittyKeys)
		return m, m.after(m.broadcast(msg))
	case Intent:
		return m, m.after(m.handleIntent(msg))
	case toastTickMsg:
		if msg.at.Equal(m.toastWake) {
			m.toastWake = time.Time{}
		}
		if !m.pruneToasts() {
			m.unmoved = true
			return m, m.armToasts()
		}
		return m, tea.Batch(m.armToasts(), m.wake())
	case trayTickMsg:
		// Ignore superseded tray timestamp ticks.
		if !m.tray.on || msg.n != m.tray.ticks {
			m.unmoved = true
			return m, nil
		}
		return m, m.trayTick()
	case sheetTickMsg:
		return m, m.wake()
	case leaderTickMsg:
		return m, m.leaderRanOut(msg)
	case sweepTickMsg:
		return m, m.after(m.sweepStep(msg))
	case Addressed:
		if e := m.entryOf(msg.Addressee()); e != nil {
			return m, m.after(m.send(e, msg))
		}
		if s := m.sheetEntry(msg.Addressee()); s != nil {
			return m, m.after(m.send(s, msg))
		}
		if o := m.overlayOf(msg.Addressee()); o != nil {
			return m, m.after(m.send(o, msg))
		}
		// Deliver late messages even after a card leaves the window manager (for example when its tab or window closed mid-operation)
		// so it can finish cleanup or reap child processes.
		if c := msg.Addressee(); c != nil {
			_, cmd := c.Update(msg)
			return m, cmd
		}
		return m, nil
	}
	return m, m.after(m.broadcast(msg))
}

// after wakes the frame clock if a message arrived while resting.
func (m *Model) after(cmd tea.Cmd) tea.Cmd {
	// Reset idle frame counter on input.
	m.idle = 0
	if !m.resting {
		return cmd
	}
	wake := m.wake()
	if cmd == nil {
		return wake
	}
	return tea.Batch(cmd, wake)
}

// canRest reports whether the clock can stop and rest immediately: true whenever motion is off, the window is blurred, an overlay
// text/search cursor is focused (and the overlay itself is not animating), or nothing busy is running.
func (m *Model) canRest() bool {
	if m.overlay != nil && m.cursor() != nil {
		return !wakes(m.overlay.card)
	}
	if m.awake() || m.beating() {
		return false
	}
	return m.blurred || m.motion == 0 || !m.flow().busy
}

// awake reports whether any visible card, sheet, or overlay is a Waker.
func (m *Model) awake() bool {
	if m.overlay != nil && wakes(m.overlay.card) {
		return true
	}
	if ws := m.Active(); ws != nil {
		for _, list := range [2][]*entry{ws.tiles, ws.floats} {
			for _, e := range list {
				if wakes(e.card) {
					return true
				}
				if s := showing(e); s != nil && wakes(s.card) {
					return true
				}
			}
		}
	}
	return false
}

// beating reports whether any visible non-closing card has non-Calm urgency.
func (m *Model) beating() bool {
	ws := m.Active()
	if ws == nil || m.motion == 0 {
		return false
	}
	for _, list := range [2][]*entry{ws.tiles, ws.floats} {
		for _, e := range list {
			if e.urgency != Calm && !e.closing && !hidden(e) {
				return true
			}
		}
	}
	return false
}

// flowLook captures active ambient animation state (gradient rotation, spinner frame, pulse/cascade, and busy flag).
type flowLook struct {
	turn, spin int
	live       bool
	busy       bool
}

// shows reports whether any ambient animation is active.
func (f flowLook) shows() bool { return f.live || f.turn >= 0 || f.spin >= 0 }

// flow returns the current ambient animation state.
func (m *Model) flow() flowLook {
	out := flowLook{turn: -1, spin: -1}
	if m.motion == 0 {
		return out
	}
	t := m.theme
	overlayTyping := m.overlay != nil && m.cursor() != nil
	if !overlayTyping && m.beating() {
		out.live, out.busy = true, true
	} else if !overlayTyping && m.cascade && m.focused() != nil && !t.Plain {
		out.live = true
	}
	lit := m.overlay
	if lit == nil {
		lit = m.focused()
	}
	if !overlayTyping && lit != nil && m.flowing && stepped(lit.lit.Pos, fadeSteps) > 0 {
		if _, _, w, h := lit.rect.Cells(); w >= 3 && h >= 3 {
			out.turn = m.turn(2*(w+h) - 4)
		}
	}
	spins := false
	for _, c := range m.chips {
		if c.ws.urgent || c.lane.Signal == Blocked {
			out.live, out.busy = true, true
		}
	}
	// Working sessions spin; Blocked sessions pulse.
	for _, s := range m.sessions {
		switch s.signal {
		case Working:
			spins, out.busy = true, true
		case Blocked:
			out.live, out.busy = true, true
		}
	}
	if m.docked() == nil && m.notice.Text != "" {
		switch m.notice.Signal {
		case Blocked:
			out.live, out.busy = true, true
		case Working:
			spins, out.busy = true, true
		}
	}
	if spins && len(t.Glyphs.Spinner) > 0 {
		out.spin = int(m.phase * spinRate)
	}
	return out
}

// Wake restarts the frame clock when resting.
func (m *Model) Wake() tea.Cmd {
	if !m.resting {
		return nil
	}
	return m.wake()
}

// wake exits rest and requests a frame.
func (m *Model) wake() tea.Cmd {
	m.resting = false
	m.idle = 0
	return m.clock.Wake()
}

// Active returns the currently active workspace.
func (m *Model) Active() *Workspace {
	if m.active < 0 || m.active >= len(m.spaces) {
		return nil
	}
	return m.spaces[m.active]
}

// ActiveIndex returns the active workspace index.
func (m *Model) ActiveIndex() int { return m.active }

// Workspaces returns a copy of all workspaces in order.
func (m *Model) Workspaces() []*Workspace { return append([]*Workspace(nil), m.spaces...) }

// Cards returns every open card across all workspaces, expanding tab groups into individual tabs and including attached sheets and
// overlays. Closing cards are excluded.
func (m *Model) Cards() []Card {
	var out []Card
	m.each(func(e *entry) {
		if e.closing || e == m.parting {
			return
		}
		if g, grouped := e.card.(*Tabs); grouped {
			out = append(out, g.cards...)
			return
		}
		out = append(out, e.card)
	})
	return out
}

// End sends EndedMsg to every open card (individually for tabs inside tab groups) and batches their returned commands. Cards for
// which keep returns true are skipped because another window is adopting them. Cards remain in place so subsequent layout saves
// include them.
func (m *Model) End(keep func(c Card) bool) tea.Cmd {
	var cmds []tea.Cmd
	m.each(func(e *entry) {
		if e.closing || e == m.parting {
			return
		}
		g, grouped := e.card.(*Tabs)
		if !grouped {
			if !keep(e.card) {
				cmds = append(cmds, m.send(e, EndedMsg{}))
			}
			return
		}
		for i, c := range slices.Clone(g.cards) {
			if keep(c) {
				continue
			}
			next, cmd := c.Update(EndedMsg{})
			g.keep(i, c, next)
			cmds = append(cmds, cmd)
		}
	})
	return tea.Batch(cmds...)
}

// IndexOf returns ws's index, or -1 if not found.
func (m *Model) IndexOf(ws *Workspace) int { return slices.Index(m.spaces, ws) }

// AddWorkspace appends a workspace with cards, focusing the first and activating it if first.
func (m *Model) AddWorkspace(id string, cards ...Card) (*Workspace, tea.Cmd) {
	ws := &Workspace{ID: id, ratio: m.ratio, mode: m.mode, main: m.main, shift: fast(0)}
	m.spaces = append(m.spaces, ws)
	var cmds []tea.Cmd
	for _, c := range cards {
		if c == nil {
			continue
		}
		e := m.newEntry(c, ws)
		ws.addTile(e, m.grid())
		if ws.focus == nil {
			ws.focus = e
		}
		cmds = append(cmds, c.Init())
	}
	if len(m.spaces) == 1 {
		m.active = 0
		if ws.focus != nil {
			cmds = append(cmds, m.send(ws.focus, FocusMsg{Focused: true}))
		}
	}
	m.retarget(ws)
	m.layoutBar()
	return ws, tea.Batch(append(cmds, m.wake())...)
}

// Switch activates workspace i with a horizontal slide transition.
func (m *Model) Switch(i int) tea.Cmd {
	if i < 0 || i >= len(m.spaces) || i == m.active {
		return m.nudge()
	}
	old := m.Active()
	dir := 1.0
	if i < m.active {
		dir = -1
	}
	var cmds []tea.Cmd
	cmds = append(cmds, m.closeTray())
	if old != nil {
		cmds = append(cmds, m.letGo())
		m.pointAt(nil, 0, 0)
		m.sel = nil
		if old.focus != nil {
			cmds = append(cmds, m.send(old.focus, FocusMsg{}))
		}
		old.shift.Set(-dir * float64(m.width))
		m.leaving = old
	}
	m.active = i
	ws := m.spaces[i]
	ws.urgent = false
	ws.shift.Pos, ws.shift.Vel = dir*float64(m.width), 0
	ws.shift.Set(0)
	if m.motion == 0 {
		ws.shift.Snap()
		m.leaving = nil
	}
	m.hover = nil
	if ws.focus == nil && len(ws.tiles) > 0 {
		ws.focus = ws.tiles[0]
	}
	if ws.focus != nil {
		ws.focus.decode = 0
		if m.overlay == nil {
			cmds = append(cmds, m.send(ws.focus, FocusMsg{Focused: true}))
		}
	}
	m.retarget(ws)
	m.layoutBar()
	return tea.Batch(append(cmds, m.wake())...)
}

// RemoveWorkspace deletes workspace i and switches to a neighbor if it was active.
func (m *Model) RemoveWorkspace(i int) tea.Cmd {
	if i < 0 || i >= len(m.spaces) || len(m.spaces) == 1 {
		return m.nudge()
	}
	ws := m.spaces[i]
	var cmds []tea.Cmd
	if i == m.active {
		next := i - 1
		if next < 0 {
			next = 1
		}
		cmds = append(cmds, m.Switch(next))
	}
	for _, e := range ws.entries() {
		cmds = append(cmds, m.dropSheets(e), m.send(e, FocusMsg{}), m.send(e, ClosedMsg{}))
	}
	m.reshape()
	m.spaces = slices.Delete(m.spaces, i, i+1)
	if m.leaving == ws {
		m.leaving = nil
	}
	if m.active > i {
		m.active--
	}
	m.layoutBar()
	return tea.Batch(append(cmds, m.wake())...)
}

// Open opens c in ws (tiled or floating), or focuses an existing card with the same key.
func (m *Model) Open(ws *Workspace, c Card) tea.Cmd { return m.OpenFrom(ws, c, Box{}) }

// OpenFrom opens c in ws, animating from origin if provided.
func (m *Model) OpenFrom(ws *Workspace, c Card, origin Box) tea.Cmd {
	if ws == nil || c == nil {
		return nil
	}
	if have := ws.find(keyOf(c)); have != nil {
		if g, grouped := have.card.(*Tabs); grouped && keyOf(g) != keyOf(c) {
			if held := g.held(keyOf(c)); held != nil {
				wasShowing := showing(have)
				have.dirty = true
				sel := g.Select(slices.Index(g.cards, held))
				var arm tea.Cmd
				if now := showing(have); now != nil && now != wasShowing {
					arm = m.showSheet(have)
				}
				return tea.Batch(sel, arm, m.focusEntry(have))
			}
		}
		return m.focusEntry(have)
	}
	for _, other := range m.spaces {
		if have := other.find(keyOf(c)); have != nil && other != ws {
			return m.relocate(have, ws)
		}
	}
	e := m.adopt(ws, c, origin)
	cmds := []tea.Cmd{c.Init(), m.focusEntry(e), m.trimFloats(ws)}
	m.retarget(ws)
	return tea.Batch(append(cmds, m.wake())...)
}

// adopt inserts c into ws as a tile or float growing from origin.
func (m *Model) adopt(ws *Workspace, c Card, origin Box) *entry {
	e := m.newEntry(c, ws)
	e.origin = origin
	if !floats(c) {
		ws.addTile(e, m.grid())
		return e
	}
	e.floating = true
	e.fbox = m.floatBox(e, Box{})
	ws.addFloat(e)
	return e
}

// trimFloats closes the oldest non-focused floats when ws exceeds maxFloatPile.
func (m *Model) trimFloats(ws *Workspace) tea.Cmd {
	var cmds []tea.Cmd
	for over := ws.liveFloats() - maxFloatPile; over > 0; over-- {
		at := slices.IndexFunc(ws.floats, func(e *entry) bool { return !e.closing && e != ws.focus })
		if at < 0 {
			break
		}
		cmds = append(cmds, m.closeEntry(ws.floats[at]))
	}
	return tea.Batch(cmds...)
}

// OpenHere opens c in the active workspace.
func (m *Model) OpenHere(c Card) tea.Cmd { return m.Open(m.Active(), c) }

// Close closes c wherever it is open (removing tabs from their group).
func (m *Model) Close(c Card) tea.Cmd {
	if e, g := m.groupOf(c); g != nil {
		return m.closeTab(e, g, c)
	}
	if e := m.entryOf(c); e != nil {
		return m.closeEntry(e)
	}
	return nil
}

// CloseFocused closes the active card or tab if Closable.
func (m *Model) CloseFocused() tea.Cmd {
	e := m.focused()
	if e == nil || !closable(e.card) {
		return m.nudge()
	}
	if g, grouped := e.card.(*Tabs); grouped {
		if shown, _ := g.Active(); shown != nil && closable(shown) {
			return m.closeTab(e, g, shown)
		}
		return m.nudge()
	}
	return m.closeEntry(e)
}

// Focus switches to c's workspace, selects its tab if grouped, and focuses it.
func (m *Model) Focus(c Card) tea.Cmd {
	e := m.entryOf(c)
	if e == nil {
		return nil
	}
	var cmds []tea.Cmd
	if g, grouped := e.card.(*Tabs); grouped && e.card != c {
		if i := slices.Index(g.cards, c); i >= 0 && i != g.active {
			wasShowing := showing(e)
			e.dirty = true
			cmds = append(cmds, g.Select(i))
			if now := showing(e); now != nil && now != wasShowing {
				cmds = append(cmds, m.showSheet(e))
			}
		}
	}
	return tea.Batch(append(cmds, m.focusEntry(e))...)
}

// OpenOrFocus focuses an existing card matching c's key, or opens c in the active workspace.
func (m *Model) OpenOrFocus(c Card) tea.Cmd {
	if c == nil {
		return nil
	}
	if have, _ := m.Find(keyOf(c)); have != nil {
		return m.Focus(have)
	}
	return m.Open(m.Active(), c)
}

// Replace swaps old with next in place (sending ClosedMsg to old), or focuses an existing card with next's key.
func (m *Model) Replace(old, next Card) tea.Cmd {
	if next == nil {
		return nil
	}
	if have, _ := m.Find(keyOf(next)); have != nil && have != old {
		return m.Focus(have)
	}
	e := m.entryOf(old)
	if e == nil || e.closing {
		return m.OpenHere(next)
	}
	if g, grouped := e.card.(*Tabs); grouped && e.card != old {
		g.cards[slices.Index(g.cards, old)] = next
	} else {
		e.card = next
	}
	cmds := []tea.Cmd{m.dropSheetsOf(e, old)}
	_, blurred := old.Update(FocusMsg{})
	_, closed := old.Update(ClosedMsg{})
	cmds = append(cmds, blurred, closed, next.Init())
	e.dirty, e.decode, e.urgency, e.button = true, 0, Calm, 0
	if e.ws != nil && e.ws.focus == e && e.ws == m.Active() && m.overlay == nil {
		cmds = append(cmds, m.send(e, FocusMsg{Focused: true}))
	}
	m.reshape()
	return tea.Batch(append(cmds, m.wake())...)
}

// Reshaped reports whether workspace, card, focus, or layout state changed since the last call.
func (m *Model) Reshaped() bool {
	changed := m.reshaped
	m.reshaped = false
	return changed
}

// LayoutChanged marks layout state as changed for persistence.
func (m *Model) LayoutChanged() { m.reshape() }

// reshape marks layout state changed and invalidates bar layout.
func (m *Model) reshape() {
	m.reshaped = true
	m.barGen++
}

// Pointer returns the last reported pointer cell and timestamp when all-motion tracking is active.
func (m *Model) Pointer() (x, y int, at time.Time, ok bool) {
	if m.mouse != tea.MouseModeAllMotion || m.pointer.at.IsZero() {
		return 0, 0, time.Time{}, false
	}
	return m.pointer.x, m.pointer.y, m.pointer.at, true
}

// ToastRegion returns the bounding screen box of live toasts at their target positions, or false if none.
func (m *Model) ToastRegion() (Box, bool) {
	var out Box
	for _, tt := range m.toasts {
		if tt.gone {
			continue
		}
		d := m.toastRows(tt)
		if d.w <= 0 {
			continue
		}
		at := Box{X: max(m.width-m.edgeX()-d.w, 0), Y: int(math.Round(tt.y.Target)), W: d.w, H: d.h}
		if out.empty() {
			out = at
			continue
		}
		x0, y0 := min(out.X, at.X), min(out.Y, at.Y)
		x1, y1 := max(out.X+out.W, at.X+at.W), max(out.Y+out.H, at.Y+at.H)
		out = Box{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
	}
	if out.empty() {
		return Box{}, false
	}
	// Clamp region to stage bounds.
	x0, y0 := max(out.X, 0), max(out.Y, barHeight)
	x1, y1 := min(out.X+out.W, m.width), min(out.Y+out.H, m.height)
	return Box{X: x0, Y: y0, W: max(x1-x0, 0), H: max(y1-y0, 0)}, true
}

// Find returns the card matching key and its workspace, searching inside tab groups.
func (m *Model) Find(key string) (Card, *Workspace) {
	for _, ws := range m.spaces {
		if e := ws.find(key); e != nil {
			if g, grouped := e.card.(*Tabs); grouped && keyOf(g) != key {
				return g.held(key), ws
			}
			return e.card, ws
		}
	}
	return nil, nil
}

// Has reports whether any open card matches key.
func (m *Model) Has(key string) bool {
	c, _ := m.Find(key)
	return c != nil
}

// Focused returns the focused card on the active workspace, or nil.
func (m *Model) Focused() Card {
	if e := m.focused(); e != nil {
		return e.card
	}
	return nil
}

// WorkspaceOf returns the workspace containing c, or nil.
func (m *Model) WorkspaceOf(c Card) *Workspace {
	if e := m.entryOf(c); e != nil {
		return e.ws
	}
	return nil
}

// HasOverlay reports whether an overlay (such as Settings, Palette, or a modal dialog) is currently shown over the stage.
func (m *Model) HasOverlay() bool { return m.overlay != nil }

// Covered reports whether c is occluded by a zoomed tile or is an inactive tab.
func (m *Model) Covered(c Card) bool {
	e := m.entryOf(c)
	if e == nil {
		return false
	}
	if hidden(e) {
		return true
	}
	if g, ok := e.card.(*Tabs); ok && e.card != c {
		shown, _ := g.Active()
		return shown != c
	}
	return false
}

// FocusDir moves focus to the nearest tile in direction d (or from a float back to tiles).
func (m *Model) FocusDir(d Dir) tea.Cmd {
	ws := m.Active()
	e := m.focused()
	if ws == nil || e == nil {
		return nil
	}
	if e.floating {
		if len(ws.tiles) == 0 {
			return m.nudge()
		}
		return m.focusEntry(ws.tiles[0])
	}
	// Temporarily unzoom to locate the neighbor in the underlying layout.
	zoomed := ws.zoom
	if zoomed != nil {
		ws.zoom = nil
		m.retarget(ws)
	}
	n := ws.neighbor(e, d)
	if n == nil {
		if zoomed != nil {
			ws.zoom = zoomed
			m.retarget(ws)
		}
		return m.nudge()
	}
	return m.focusEntry(n)
}

// Cycle moves focus k steps through tiles and floats, wrapping around.
func (m *Model) Cycle(k int) tea.Cmd {
	ws := m.Active()
	if ws == nil {
		return nil
	}
	all := ws.entries()
	if len(all) < 2 {
		return m.nudge()
	}
	i := slices.Index(all, ws.focus)
	return m.focusEntry(all[((i+k)%len(all)+len(all))%len(all)])
}

// floatStepX and floatStepY define keyboard nudge increments for floating windows.
const floatStepX, floatStepY = 4, 2

// Move swaps the focused tile with its neighbor in direction d, or nudges a floating window.
func (m *Model) Move(d Dir) tea.Cmd {
	ws := m.Active()
	e := m.focused()
	if ws == nil || e == nil {
		return nil
	}
	if e.floating {
		dx, dy := 0, 0
		switch d {
		case Left:
			dx = -floatStepX
		case Right:
			dx = floatStepX
		case Up:
			dy = -floatStepY
		case Down:
			dy = floatStepY
		}
		e.fbox.X += dx
		e.fbox.Y += dy
		m.retarget(ws)
		return m.wake()
	}
	n := ws.neighbor(e, d)
	if n == nil {
		return m.nudge()
	}
	ws.swap(e, n)
	m.retarget(ws)
	return m.wake()
}

// SwapMaster swaps the focused tile with the master tile (or the master with the second tile).
func (m *Model) SwapMaster() tea.Cmd {
	ws := m.Active()
	e := m.focused()
	if ws == nil || e == nil || len(ws.tiles) < 2 || e.floating {
		return m.nudge()
	}
	other := ws.tiles[0]
	if e == other {
		other = ws.tiles[1]
	}
	ws.swap(e, other)
	m.retarget(ws)
	return m.wake()
}

// ToggleZoom toggles fullscreen zoom on the focused tile.
func (m *Model) ToggleZoom() tea.Cmd {
	ws := m.Active()
	e := m.focused()
	if ws == nil || e == nil {
		return nil
	}
	return m.setZoom(e, ws.zoom != e)
}

// ToggleFloat toggles floating state on the focused card.
func (m *Model) ToggleFloat() tea.Cmd {
	e := m.focused()
	if e == nil {
		return nil
	}
	return m.setFloat(e, !e.floating)
}

// Resize adjusts the master ratio or dwindle split by delta, rattling if clamped.
func (m *Model) Resize(delta float64) tea.Cmd {
	ws := m.Active()
	if ws == nil {
		return nil
	}
	if ws.mode == Dwindle {
		n := ws.tree.find(m.focused())
		if n == nil || n.parent == nil {
			return m.nudge()
		}
		p := n.parent
		if p.b == n {
			delta = -delta
		}
		lo, hi := p.splitRange(m.grid())
		was := min(max(p.ratio, lo), hi)
		r := min(max(was+delta, lo), hi)
		if r == was {
			return m.nudge()
		}
		p.ratio = r
		m.retarget(ws)
		return m.wake()
	}
	st := m.stage()
	lo, hi := masterRange(st.W, st.H, m.grid())
	was := min(max(ws.ratio, lo), hi)
	r := min(max(was+delta, lo), hi)
	if r == was {
		return m.nudge()
	}
	ws.ratio = r
	m.retarget(ws)
	return m.wake()
}

// FlipSplit toggles the split orientation of the focused tile's parent node in Dwindle mode.
func (m *Model) FlipSplit() tea.Cmd {
	ws := m.Active()
	e := m.focused()
	if ws == nil || e == nil || ws.mode != Dwindle || !ws.flipSplit(e) {
		return m.nudge()
	}
	m.retarget(ws)
	return m.wake()
}

// SetMainCount adjusts the number of tiles in the master area.
func (m *Model) SetMainCount(delta int) tea.Cmd {
	ws := m.Active()
	if ws == nil || ws.mode != Master {
		return m.nudge()
	}
	next := min(max(ws.MainCount()+delta, 1), max(len(ws.live()), 1))
	if next == ws.MainCount() {
		return m.nudge()
	}
	ws.main = next
	m.retarget(ws)
	return m.wake()
}

// SetLayout switches the active workspace between Master and Dwindle modes.
func (m *Model) SetLayout(mode Mode) tea.Cmd {
	ws := m.Active()
	if ws == nil || ws.mode == mode {
		return nil
	}
	ws.mode = mode
	if mode == Dwindle {
		ws.rebuildTree(m.stage(), m.grid())
	} else {
		ws.syncTiles()
		ws.tree = nil
	}
	m.retarget(ws)
	return m.wake()
}

// stage returns the stage bounding box below the bar and within vertical margins.
func (m *Model) stage() Box {
	top, bottom := m.margins()
	return Box{0, top, m.width, max(m.stageHeight()-top-bottom, 0)}
}

// margins returns top and bottom vertical stage margins, omitting bottom margin on compact terminals.
func (m *Model) margins() (top, bottom int) {
	room := m.stageHeight()
	top = min(space.InsetY, room)
	if m.height > compactRows && room-top-space.InsetY >= m.grid().minH {
		bottom = space.InsetY
	}
	return top, bottom
}

// edgeX returns the horizontal margin shared by bar items, toasts, and tray.
func (m *Model) edgeX() int { return edgeLead }

// toastTop returns the screen row where the first toast starts: one row below the window top border, so toasts never slice across
// headers or close marks.
func (m *Model) toastTop() int {
	top, _ := m.margins()
	return min(barHeight+top+1, max(m.height-1, barHeight))
}

// gap stores horizontal and vertical spacing between tiled windows.
type gap struct {
	x, y int
}

// gaps returns the inter-window spacing matching frame padding.
func (m *Model) gaps() gap { return gap{x: m.insetX(), y: space.InsetY} }

// grid combines inter-window gaps with current minimum frame sizes.
func (m *Model) grid() grid { return grid{gap: m.gaps(), minimums: minimumsAt(m.insetX())} }

// insetX returns horizontal frame padding, reduced on narrow terminals.
func (m *Model) insetX() int { return space.InsetXAt(m.width) }

// ToggleLayout toggles the active workspace between Master and Dwindle modes.
func (m *Model) ToggleLayout() tea.Cmd {
	ws := m.Active()
	if ws == nil {
		return nil
	}
	if ws.mode == Dwindle {
		return m.SetLayout(Master)
	}
	return m.SetLayout(Dwindle)
}

// ResetLayout resets ratios, split weights, and main count in the active workspace.
func (m *Model) ResetLayout() tea.Cmd {
	ws := m.Active()
	if ws == nil {
		return nil
	}
	ws.ratio = m.ratio
	ws.main = m.main
	ws.tree.even()
	for _, e := range ws.tiles {
		e.weight = 1
	}
	m.retarget(ws)
	return m.wake()
}

// Ratio returns the master ratio for the active workspace.
func (m *Model) Ratio() float64 {
	if ws := m.Active(); ws != nil {
		return ws.ratio
	}
	return m.ratio
}

// Attention sets urgency on c until focused (Calm clears it).
func (m *Model) Attention(c Card, u Urgency) tea.Cmd {
	e := m.entryOf(c)
	if e == nil {
		return nil
	}
	return m.attention(e, u)
}

func (m *Model) attention(e *entry, u Urgency) tea.Cmd {
	if e == m.focused() && u != Calm {
		e.urgency = Calm
		return m.nudge()
	}
	e.urgency = u
	if u != Calm && e.ws != m.Active() {
		e.ws.urgent = true
	}
	return m.wake()
}

// UrgencyOf returns the urgency that the card requests.
func (m *Model) UrgencyOf(c Card) Urgency {
	if e := m.entryOf(c); e != nil {
		return e.urgency
	}
	return Calm
}

// SetTheme replaces the palette and the border set, and repaints every card.
func (m *Model) SetTheme(t theme.Theme) {
	m.theme = t
	m.look++
	m.rings = map[int][]color.Color{}
	// Solid borders do not allocate per-length gradient caches or animate rotation.
	m.flowing = !t.Plain && len(t.Ring) > 1 && slices.ContainsFunc(t.Ring[1:], func(c color.Color) bool { return !theme.SameColor(c, t.Ring[0]) })
	m.stillRing = []color.Color{t.Ice}
	if !t.Plain && len(t.Ring) > 0 && t.Ring[0] != nil {
		m.stillRing = []color.Color{t.Ring[0]}
	}
	// Dirty all entries so Surface/Text tints recompute for the new theme.
	m.each(func(e *entry) {
		e.dirty, e.dim = true, -1
		switch c := e.card.(type) {
		case *Palette:
			c.setTheme(t)
		case *Tabs:
			c.SetTheme(t)
			c.glyph = t.Glyphs.Card
		}
	})
}

// owe marks a redraw pending unless the message handler set unmoved=true.
func (m *Model) owe() {
	if !m.unmoved {
		m.owed = true
	}
}

// Repaint marks all cards dirty for redraw on the next frame.
func (m *Model) Repaint() {
	m.owed = true
	m.each(func(e *entry) { e.dirty = true })
}

// Redraw schedules a frame redraw without dirtying card contents (for bar/chrome updates).
func (m *Model) Redraw() { m.owed = true }

// Touch marks c dirty for redraw on the next frame and wakes the clock if resting.
func (m *Model) Touch(c Card) tea.Cmd {
	e := m.entryOf(c)
	if e == nil {
		e = m.sheetEntry(c)
	}
	if e == nil {
		e = m.overlayOf(c)
	}
	// Keep redraw pending so manager chrome also refreshes.
	m.owed = true
	if e == nil {
		return nil
	}
	e.dirty = true
	return m.after(nil)
}

// each invokes fn for every workspace entry, sheet, active/parting overlay, and covered overlay.
func (m *Model) each(fn func(e *entry)) {
	for _, ws := range m.spaces {
		for _, e := range ws.entries() {
			fn(e)
			for _, s := range e.sheets {
				fn(s)
			}
		}
	}
	for _, e := range append([]*entry{m.overlay, m.parting}, m.covered...) {
		if e != nil {
			fn(e)
		}
	}
}

// SetMotion scales animation speed in [0, 1], snapping immediately when set to 0.
func (m *Model) SetMotion(scale float64) {
	m.motion = min(max(scale, 0), 1)
	if m.motion == 0 {
		m.snap()
	}
}

// SetCascade enables or disables the focus-border comet animation.
func (m *Model) SetCascade(on bool) {
	if m.cascade != on {
		m.cascade = on
		m.owed = true
	}
}

// SetDirect toggles skipping ANSI text serialization in View when the terminal renderer consumes Composed() cell lines directly.
func (m *Model) SetDirect(on bool) { m.direct = on }

// SetStatus updates the terminal Program Status Protocol value when changed.
func (m *Model) SetStatus(ps *tea.ProgramStatus) {
	if ps == nil && m.status == nil || ps != nil && m.status != nil && *ps == *m.status {
		return
	}
	m.status = ps
	m.owed = true
}

// SetWindowTitle updates the terminal window title when changed.
func (m *Model) SetWindowTitle(title string) {
	if m.title != title {
		m.title = title
		m.owed = true
	}
}

// SetBar sets the callback that supplies per-frame bar status.
func (m *Model) SetBar(fn func() Status) { m.report = fn }

// SetEmptyHints sets the action IDs displayed on the empty stage.
func (m *Model) SetEmptyHints(ids ...string) { m.empty = ids }

// resizeHold is the number of frames to defer card re-renders during live terminal resizing.
const resizeHold = 6

// SetSize updates terminal dimensions, snaps window bounds, and reflows bar and toasts.
func (m *Model) SetSize(w, h int) {
	if (w != m.width || h != m.height) && m.motion > 0 {
		m.hold = resizeHold
	}
	m.width, m.height = max(w, 0), max(h, 0)
	for _, ws := range m.spaces {
		m.retarget(ws)
		for _, e := range ws.entries() {
			if e.placed && !e.held && !e.closing {
				e.rect.Snap()
			}
		}
		ws.shift.Snap()
	}
	m.leaving = nil
	m.parting = nil
	m.veil.Snap()
	m.placeOverlay()
	if m.overlay != nil {
		m.overlay.rect.Snap()
	}
	m.layoutBar()
	m.chipX.Snap()
	m.chipW.Snap()
	m.fieldX.Snap()
	m.fieldW.Snap()
	// Snap toast vertical positions and evict any that no longer fit.
	m.stackToasts()
	for _, t := range m.toasts {
		t.y.Snap()
	}
	m.crowdToasts()
}

// Size returns the last configured terminal dimensions.
func (m *Model) Size() (int, int) { return m.width, m.height }

// settling reports whether a resize hold is currently active.
func (m *Model) settling() bool { return m.hold > 0 }

func (m *Model) stageHeight() int { return max(m.height-barHeight, 0) }

func (m *Model) focused() *entry {
	ws := m.Active()
	if ws == nil {
		return nil
	}
	return ws.focus
}

// overlayOf returns the active or covered overlay entry matching or containing c, or nil.
func (m *Model) overlayOf(c Card) *entry {
	if c == nil {
		return nil
	}
	for _, e := range append([]*entry{m.overlay}, m.covered...) {
		if e == nil {
			continue
		}
		if h, ok := e.card.(Holder); e.card == c || ok && h.Holds(c) {
			return e
		}
	}
	return nil
}

func (m *Model) entryOf(c Card) *entry {
	if c == nil {
		return nil
	}
	for _, ws := range m.spaces {
		if e := ws.holds(c); e != nil {
			return e
		}
	}
	return nil
}

func (m *Model) newEntry(c Card, ws *Workspace) *entry {
	e := &entry{id: m.nextID, card: c, ws: ws, rect: anim.NewRect(0, 0, 0, 0), open: fast(0), lit: fast(0), hover: fast(0), pulse: fast(0), hide: fast(0), shake: anim.NewValueWith(0, anim.Rattle), weight: 1, dim: -1, dirty: true}
	m.nextID++
	e.open.Set(1)
	return e
}

// focusEntry focuses e, switching workspaces and raising floats as needed.
func (m *Model) focusEntry(e *entry) tea.Cmd {
	var cmds []tea.Cmd
	m.reshape()
	if i := slices.Index(m.spaces, e.ws); i >= 0 && i != m.active {
		cmds = append(cmds, m.Switch(i))
	}
	ws := e.ws
	if ws.focus == e {
		if e.floating {
			ws.raise(e)
		}
		return tea.Batch(append(cmds, m.wake())...)
	}
	if ws.focus != nil {
		cmds = append(cmds, m.send(ws.focus, FocusMsg{}))
	}
	ws.focus = e
	e.decode = 0
	e.urgency = Calm
	if e.floating {
		ws.raise(e)
	}
	if ws.zoom != nil && ws.zoom != e && !e.floating {
		ws.zoom = nil
		m.retarget(ws)
	}
	if ws == m.Active() && m.overlay == nil {
		cmds = append(cmds, m.send(e, FocusMsg{Focused: true}))
	}
	return tea.Batch(append(cmds, m.wake())...)
}

// closeEntry starts the closing animation for e and updates focus.
func (m *Model) closeEntry(e *entry) tea.Cmd {
	if e.closing {
		return nil
	}
	ws := e.ws
	if m.grab != nil && m.grab.e == e {
		m.letGo()
	}
	m.unpoint(e)
	if m.sel != nil && m.sel.e == e {
		m.sel = nil
	}
	if m.hover == e {
		m.hover = nil
	}
	e.closing = true
	e.held = false
	e.open.Set(0)
	ws.removeLeaf(e)
	cmds := []tea.Cmd{m.dropSheets(e), m.send(e, FocusMsg{}), m.send(e, ClosedMsg{})}
	wasFocus := ws.focus == e
	if ws.zoom == e {
		ws.zoom = nil
	}
	if wasFocus {
		ws.focus = nil
		if next := m.nextFocus(ws, e); next != nil {
			ws.focus = next
			next.decode = 0
			if ws == m.Active() && m.overlay == nil {
				cmds = append(cmds, m.send(next, FocusMsg{Focused: true}))
			}
		}
	}
	if m.motion == 0 {
		m.drop(e)
	} else {
		m.retarget(ws)
	}
	return tea.Batch(append(cmds, m.wake())...)
}

// nextFocus chooses the next entry to focus after gone closes (top float, then nearest tile).
func (m *Model) nextFocus(ws *Workspace, gone *entry) *entry {
	for i := len(ws.floats) - 1; i >= 0; i-- {
		if e := ws.floats[i]; e != gone && !e.closing {
			return e
		}
	}
	i := slices.Index(ws.tiles, gone)
	for d := 0; d < len(ws.tiles); d++ {
		for _, j := range []int{i + d, i - d} {
			if j >= 0 && j < len(ws.tiles) && ws.tiles[j] != gone && !ws.tiles[j].closing {
				return ws.tiles[j]
			}
		}
	}
	return nil
}

// drop removes a closed entry from its workspace and reflows.
func (m *Model) drop(e *entry) {
	e.ws.remove(e)
	m.retarget(e.ws)
}

func (m *Model) setZoom(e *entry, on bool) tea.Cmd {
	ws := e.ws
	if e.floating || e.closing {
		return m.nudge()
	}
	if on {
		ws.zoom = e
	} else if ws.zoom == e {
		ws.zoom = nil
	} else {
		return nil
	}
	m.retarget(ws)
	return tea.Batch(m.focusEntry(e), m.wake())
}

func (m *Model) setFloat(e *entry, on bool) tea.Cmd {
	ws := e.ws
	if e.floating == on || e.closing {
		return nil
	}
	ws.remove(e)
	e.floating = on
	if on {
		e.fbox = m.floatBox(e, e.frame())
		ws.addFloat(e)
	} else {
		e.fit = Box{}
		ws.addTile(e, m.grid())
	}
	ws.focus = e
	m.retarget(ws)
	return m.wake()
}

// floatBox computes the initial stage bounds for a floating card.
func (m *Model) floatBox(e *entry, from Box) Box {
	st := m.stage()
	cw, ch := minSize(e.card)
	e.fit = Box{W: max(cw, 0), H: max(ch, 0)}
	w, h := 0, 0
	if cw > 0 {
		w = cw + 2 + 2*m.insetX()
	}
	if ch > 0 {
		h = ch + 2 + 2*space.InsetY
	}
	if !from.empty() {
		w, h = max(w, from.W*9/10), max(h, from.H*9/10)
	}
	if w <= 0 {
		w = st.W*3/5 + 2 + 2*m.insetX()
	}
	if h <= 0 {
		h = st.H*3/5 + 2 + 2*space.InsetY
	}
	least := m.grid()
	w, h = min(max(w, least.minW), st.W), min(max(h, least.minH), st.H)
	x, y := st.X+(st.W-w)/2, st.Y+(st.H-h)/2
	if !from.empty() {
		x, y = from.X+(from.W-w)/2, from.Y+(from.H-h)/2
	}
	return clampIn(Box{x, y, w, h}, st)
}

// clampIn clamps b inside area while keeping at least 4x3 cells.
func clampIn(b, area Box) Box {
	b.W, b.H = min(max(b.W, 4), max(area.W, 4)), min(max(b.H, 3), max(area.H, 3))
	b.X = min(max(b.X, area.X), max(area.X+area.W-b.W, area.X))
	b.Y = min(max(b.Y, area.Y), max(area.Y+area.H-b.H, area.Y))
	return b
}

// retarget recomputes resting boxes for all entries in ws and updates animation targets.
func (m *Model) retarget(ws *Workspace) {
	m.reshape()
	if m.width == 0 || m.height == 0 {
		return
	}
	live := ws.live()
	weights := make([]float64, 0, len(live))
	for _, e := range live {
		weights = append(weights, e.weight)
	}
	st := m.stage()
	if ws.mode == Dwindle && ws.tree != nil {
		ws.tree.layout(st, m.grid())
	} else {
		boxes := arrange(st.W, st.H, len(live), ws.ratio, weights, m.grid(), ws.MainCount())
		for i, e := range live {
			e.box = boxes[i]
			e.box.X += st.X
			e.box.Y += st.Y
		}
	}
	// Zoomed windows fill the stage including vertical margins.
	if ws.zoom != nil {
		ws.zoom.box = st
	}
	for _, e := range ws.floats {
		e.fbox = clampIn(e.fbox, st)
		e.box = e.fbox
	}
	for _, e := range ws.entries() {
		m.aim(e)
	}
}

// aim updates e's animation targets from its resting box.
func (m *Model) aim(e *entry) {
	b := e.box
	if !e.placed {
		x, y, w, h := shrunk(b, popShare)
		if !e.origin.empty() {
			x, y, w, h = grown(e.origin, b, originShare)
		}
		e.rect = anim.NewRect(x, y, w, h)
		e.placed = true
	}
	if e.closing {
		cx, cy, cw, ch := shrunk(e.box, closeShare)
		e.rect.Set(cx, cy, cw, ch)
	} else if !e.held {
		e.rect.Set(float64(b.X), float64(b.Y), float64(b.W), float64(b.H))
	}
	if m.motion == 0 && !e.held {
		e.rect.Snap()
		e.open.Snap()
		e.decode = 1
	}
}

// snap immediately completes all window, bar, and overlay animations.
func (m *Model) snap() {
	for _, ws := range m.spaces {
		for _, e := range ws.entries() {
			if e.placed && !e.held {
				e.rect.Snap()
				e.open.Snap()
				e.decode = 1
			}
			e.shake.Snap()
		}
		ws.shift.Snap()
	}
	m.leaving = nil
	m.parting = nil
	m.veil.Snap()
	if m.overlay != nil {
		m.overlay.rect.Snap()
		m.overlay.open.Snap()
		m.overlay.shake.Snap()
	}
	m.chipX.Snap()
	m.chipW.Snap()
	m.fieldX.Snap()
	m.fieldW.Snap()
}

// nudge triggers a horizontal shake on the overlay or focused frame.
func (m *Model) nudge() tea.Cmd {
	e := m.overlay
	if e == nil {
		e = m.focused()
	}
	if e == nil || m.motion == 0 {
		return nil
	}
	e.shake.Kick(nudgeImpulse * m.motion)
	return m.wake()
}

// letGo releases any active drag, resize, or Grabber hold, forwarding a release event if needed.
func (m *Model) letGo() tea.Cmd {
	if m.grab != nil {
		m.grab.e.held = false
		m.grab = nil
	}
	m.resizer = nil
	h := m.held
	m.held = nil
	if h == nil || h.closing {
		return nil
	}
	return m.forward(h, tea.MouseReleaseMsg(tea.Mouse{X: m.pointer.x, Y: m.pointer.y, Button: tea.MouseLeft}))
}

// pointAt updates Hoverer state for the content under the pointer, returning true if visuals changed.
func (m *Model) pointAt(e *entry, x, y int) bool {
	changed := false
	if old := m.pointed; old != nil && old != e {
		if m.hoverAt(old, -1, -1) {
			old.dirty, changed = true, true
		}
	}
	m.pointed = e
	if e != nil && m.hoverAt(e, x, y) {
		e.dirty, changed = true, true
	}
	return changed
}

// unpoint clears pointer hover and Grabber holds when an entry leaves view.
func (m *Model) unpoint(e *entry) {
	if m.pointed == e {
		m.pointed = nil
		if m.hoverAt(e, -1, -1) {
			e.dirty = true
		}
	}
	if m.held == e {
		m.held = nil
		m.send(e, tea.MouseReleaseMsg(tea.Mouse{X: -1, Y: -1, Button: tea.MouseLeft}))
	}
}

// pointedAt returns the Hoverer target and content-relative coordinates at stage point (sx, sy), or nil.
func (m *Model) pointedAt(e *entry, sx, sy int) (*entry, int, int) {
	if e == nil || e.closing || m.regionIn(e, sx, sy) != rContent {
		return nil, 0, 0
	}
	if sf, ok := m.sheetAt(e); ok && sf.frame.contains(sx, sy) {
		if !sf.shows || !sf.inner.contains(sx, sy) {
			return nil, 0, 0
		}
		return showing(e), sx - sf.inner.X, sy - sf.inner.Y
	}
	c := m.contentRect(e.frame())
	return e, sx - c.X, sy - c.Y
}

func (m *Model) send(e *entry, msg tea.Msg) tea.Cmd {
	// Mark reshaped if the message changed the active tab.
	shown := -1
	if g, grouped := e.card.(*Tabs); grouped {
		shown = g.active
	}
	wasSheet := showing(e)
	// Preserve card replacement if Update invoked Model.Replace.
	was := e.card
	c, cmd := was.Update(msg)
	if c != nil && e.card == was {
		e.card = c
	}
	if g, grouped := e.card.(*Tabs); grouped && g.active != shown {
		m.reshape()
		if now := showing(e); now != nil && now != wasSheet {
			cmd = tea.Batch(cmd, m.showSheet(e))
		}
	}
	e.dirty = true
	return cmd
}

// sendFocused delivers msg to the active overlay or focused card.
func (m *Model) sendFocused(msg tea.Msg) tea.Cmd {
	if m.overlay != nil {
		return m.send(m.overlay, msg)
	}
	if e := m.focused(); e != nil {
		return m.send(e, msg)
	}
	return nil
}

// broadcast delivers msg to all workspace cards, sheets, and active/covered overlays.
func (m *Model) broadcast(msg tea.Msg) tea.Cmd {
	var cmds []tea.Cmd
	for _, ws := range m.spaces {
		for _, e := range ws.entries() {
			cmds = append(cmds, m.send(e, msg))
			for _, s := range e.sheets {
				cmds = append(cmds, m.send(s, msg))
			}
		}
	}
	for _, e := range append([]*entry{m.overlay}, m.covered...) {
		if e != nil {
			cmds = append(cmds, m.send(e, msg))
		}
	}
	return tea.Batch(cmds...)
}

func fast(v float64) anim.Value {
	x := anim.NewValue(v)
	x.Frequency, x.Damping = fastSpring, 1
	return x
}

func flag(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// relocate moves e to ws and focuses it.
func (m *Model) relocate(e *entry, ws *Workspace) tea.Cmd {
	cmds := append(m.carry(e, ws), m.focusEntry(e))
	return tea.Batch(append(cmds, m.wake())...)
}

// carry moves e from its current workspace to ws and updates old focus.
func (m *Model) carry(e *entry, ws *Workspace) []tea.Cmd {
	old := e.ws
	var cmds []tea.Cmd
	if old.focus == e {
		cmds = append(cmds, m.send(e, FocusMsg{}))
		old.focus = m.nextFocus(old, e)
	}
	old.remove(e)
	m.retarget(old)
	e.ws = ws
	e.placed = false
	e.held = false
	if e.floating {
		e.fbox = m.floatBox(e, Box{})
		ws.addFloat(e)
	} else {
		ws.addTile(e, m.grid())
	}
	m.retarget(ws)
	return cmds
}

// NewWorkspace runs workspace.new or nudges if unregistered.
func (m *Model) NewWorkspace() tea.Cmd {
	if cmd := m.Run("workspace.new"); cmd != nil {
		return cmd
	}
	return m.nudge()
}

// CloseWorkspace runs workspace.close or falls back to RemoveWorkspace.
func (m *Model) CloseWorkspace() tea.Cmd {
	if c, ok := m.command("workspace.close"); ok {
		if !c.Ready() {
			return m.nudge()
		}
		return c.Run()
	}
	return m.RemoveWorkspace(m.active)
}

// Advance steps all animations by dt seconds and reports whether anything visible moved.
func (m *Model) Advance(dt float64) bool {
	moving := false
	for i, ws := range m.spaces {
		shown := i == m.active
		if shown || ws == m.leaving {
			if m.stepWorkspace(ws, dt, shown) {
				moving = true
			} else if ws == m.leaving {
				m.leaving = nil
			}
			continue
		}
		m.animateCards(ws, dt)
	}
	if m.overlay != nil {
		moving = m.step(m.overlay, dt, true, false) || moving
	}
	if m.parting != nil {
		moving = m.step(m.parting, dt, false, false) || moving
		if m.motion == 0 || (m.parting.open.Settled() && m.parting.open.Pos < 0.01) {
			m.parting = nil
		}
	}
	m.veil.Set(flag(m.overlay != nil))
	if m.motion == 0 {
		m.veil.Snap()
	} else {
		moving = m.veil.StepLevels(dt/m.motion, fadeSteps) || moving
	}
	moving = m.stepToasts(dt) || moving
	moving = m.stepTray(dt) || moving
	moving = m.stepBar(dt) || moving
	if m.hold > 0 {
		m.hold--
		moving = true
	}
	m.phase += dt * flowSpeed * m.motion
	m.tick++
	return moving
}

// stepWorkspace advances workspace slide and entry animations, dropping finished closing cards.
func (m *Model) stepWorkspace(ws *Workspace, dt float64, shown bool) bool {
	moving := false
	if m.motion == 0 {
		ws.shift.Snap()
	} else {
		moving = ws.shift.StepCells(dt/m.motion) || moving
	}
	for _, e := range ws.entries() {
		focused := shown && ws.focus == e && m.overlay == nil
		hovered := shown && m.hover == e
		moving = m.step(e, dt, focused, hovered) || moving
		// Advance animations on any visible sheet.
		if s := showing(e); s != nil {
			moving = m.animate(s, dt) || moving
		}
		if e.closing && e.open.Settled() && e.open.Pos < 0.01 {
			m.drop(e)
		}
	}
	return moving
}

// animateCards advances animations in off-stage workspaces and drops closing cards immediately.
func (m *Model) animateCards(ws *Workspace, dt float64) {
	for _, e := range ws.entries() {
		if e.closing {
			m.drop(e)
			continue
		}
		m.animate(e, dt)
	}
}

// animate advances e's Animator by dt and marks e dirty if its view changed.
func (m *Model) animate(e *entry, dt float64) bool {
	a, ok := e.card.(Animator)
	if !ok {
		return false
	}
	if m.motion == 0 {
		dt = 0
	} else {
		dt /= m.motion
	}
	if !a.Animate(dt) {
		return false
	}
	e.dirty = true
	return true
}

// hidden reports whether e is a tile occluded by a zoomed tile.
func hidden(e *entry) bool {
	return e.ws != nil && e.ws.zoom != nil && e.ws.zoom != e && !e.floating
}

func (m *Model) step(e *entry, dt float64, focused, hovered bool) bool {
	if m.motion == 0 {
		if !e.held {
			e.rect.Snap()
		}
		e.open.Snap()
		e.lit.Set(flag(focused))
		e.lit.Snap()
		e.hover.Set(flag(hovered))
		e.hover.Snap()
		e.pulse.Set(flag(e.urgency != Calm))
		e.pulse.Snap()
		e.hide.Set(flag(hidden(e)))
		e.hide.Snap()
		e.shake.Snap()
		e.decode = 1
		return m.animate(e, dt)
	}
	dt /= m.motion
	moving := false
	if !e.held {
		moving = e.rect.Step(dt)
	}
	// Quantize fades to discrete levels and rattle to cells; urgency beats via ambient phase without counting as motion.
	moving = e.open.StepLevels(dt, fadeSteps) || moving
	e.lit.Set(flag(focused))
	moving = e.lit.StepLevels(dt, fadeSteps) || moving
	e.hover.Set(flag(hovered))
	moving = e.hover.StepLevels(dt, fadeSteps) || moving
	e.pulse.Set(flag(e.urgency != Calm))
	moving = e.pulse.StepLevels(dt, fadeSteps) || moving
	e.hide.Set(flag(hidden(e)))
	moving = e.hide.StepLevels(dt, fadeSteps) || moving
	moving = e.shake.StepCells(dt) || moving
	if e.decode < 1 {
		e.decode = min(1, e.decode+dt/decodeTime)
		moving = true
	}
	if a, ok := e.card.(Animator); ok && a.Animate(dt) {
		e.dirty = true
		moving = true
	}
	return moving
}
