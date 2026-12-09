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
	// maxShades is the limit on the shades that the veil and the card dim keep before they start over. A screen of cell pictures has two
	// colors in every cell, and the limit is more than a screen shows at once, so the shades on screen are kept from frame to frame
	// instead of made again on every frame.
	maxShades = 1 << 16
)

// Card picked up by its title, with the pointer offset inside it and whether it has moved yet
type grab struct {
	e      *entry
	dx, dy int
	x, y   int
	moved  bool
}

// Edge being dragged to resize, with the tile beyond it in a stack or the spiral level it cuts
type resizer struct {
	e     *entry
	edge  region
	other *entry
	split *node
}

// Model is the window manager: it tiles cards per workspace, floats dialogs, animates every move and routes input.
type Model struct {
	// groups counts the tab groups made so far, and numbers the next one.
	groups  int
	theme   theme.Theme
	clock   anim.Clock
	spaces  []*Workspace
	active  int
	leaving *Workspace
	overlay *entry
	// covered lists the sticky overlays that a later overlay covered, newest last. Each shows again when the overlay above it closes.
	covered []*entry
	parting *entry
	veil    anim.Value
	// mouse is the mouse tracking mode that every frame requests from the terminal.
	mouse tea.MouseMode
	// pointer has the screen cell and the time from the terminal's last pointer report.
	pointer struct {
		x, y int
		at   time.Time
	}
	// readout gives the text that the bar shows as its last dial, and its level. It is nil when there is no readout.
	readout func() (string, Level)
	// toasts lists the toasts on screen, oldest first, including those on their way out. toastHot is the live toast under the pointer.
	// toastWake is the due time of the toast tick on its way, and zero without one. toastDue is true when a toast restarted its time during
	// a frame and needs a tick.
	toasts    []*toast
	toastHot  *toast
	toastWake time.Time
	toastDue  bool
	// notes is the notification log, oldest first, and notesRev counts its changes. silenced is true while notifications only enter the
	// log, without a toast. tray is the notification tray under the bell.
	notes    []*note
	notesRev uint64
	silenced bool
	tray     trayState
	sel      *selection
	grab     *grab
	resizer  *resizer
	held     *entry
	// pointed is the window, sheet or dialog under the pointer at its last move. It gets each move over its content (Hoverer), and a
	// notice when the pointer leaves. It is nil while the pointer is over no content.
	pointed   *entry
	hover     *entry
	hoverEdge region
	hoverX    int
	hoverY    int
	hintHot   string
	hot       barSpot
	// commandSource returns the app's commands. It is called on each use.
	commandSource func() []Command
	keys          *keys.Map
	// kittyKeys is true when the terminal answered the kitty keyboard query with flags, so it reports ctrl and shift on a letter separately.
	kittyKeys bool
	// leader is the leader key's state: whether the keys after it are waiting, their time limit and their sheet.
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
	// idle counts the frames in a row that moved nothing. The clock rests on the second such frame, so a view drawn after a moving frame
	// still gets a frame. moved is true when the last frame moved anything.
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
	// rings caches the ring gradients by ring length for a theme with a multicolored ring, and stillRing is the single color for a theme
	// with a one-color ring.
	rings     map[int][]color.Color
	flowing   bool
	stillRing []color.Color
	glyphs    map[string]uv.Cell
	card      screen
	buf       screen
	// look counts the themes and keymaps put on, and every drawing kept between frames is keyed by it. row is the scratch row for reading a
	// styled string into cells.
	look uint64
	row  screen
	// lines has a view's lines while the view is drawn again by its rows.
	lines []string
	// mirror lets the frame be drawn right to left while the window's language is written right to left, unless the app keeps it left to
	// right. keepers lists the card regions that keep their order, and rtl has the rows as last laid out right to left.
	mirror  bool
	keepers []Box
	rtl     rtlRows
	// composed counts the frames composed, and the pictures placed by position are looked up once in each.
	composed uint64
	// printed is the screen's rows as last turned into text, and emptied is the empty stage's block as last drawn.
	printed printed
	emptied laidEmpty
	// faded caches colors faded toward the surface by a card's dim, and dimmed caches colors darkened under the veil, both keyed by strength.
	faded, dimmed shadeCache
	// marks and below mark which cells in the row being drawn belong to a cell picture, in the card being drawn and in the stage under it.
	// veiled is the veil's share over the stage while the layers over the veil are drawn, and zero before.
	marks, below []bool
	veiled       float64
	// over lists the frames painted over the window that a sweep lights, from the sweep's last paint.
	over []Box
	// view is the screen as last drawn, returned while nothing that shows has changed since: a pointer moving over nothing that answers it,
	// or a frame that moved nothing. viewed is true once a screen was drawn. unmoved is true while the message being handled changed
	// nothing that shows, and owed is true when a message handled since the last drawing changed something. The view is requested at most
	// once a frame, so several messages can pass before it is drawn, and a message that changed nothing never hides an earlier change.
	view    tea.View
	viewed  bool
	unmoved bool
	owed    bool
	// fitted is the bar as last fitted, kept while its inputs stay the same. typed is the open palette's field text as last drawn, and
	// fieldWords is the closed field's words as last made.
	fitted     barFit
	typed      laidInput
	fieldWords fieldWords
	// builtins lists the manager's own commands, made once.
	builtins []Command
	// lastSel is the text that the last mouse sweep copied, and lastSelAt is the time it copied it. A copy command run later copies it again.
	lastSel   string
	lastSelAt time.Time
	// barShape is the bar's last fit, kept until the bar fits more loosely with room to spare. dialWidths has each dial's widest width and
	// its text padded to that width, with the count of the fit that last saw it, and dialGen is that count.
	barShape   barShape
	dialWidths map[dialKey]dialWidth
	dialGen    uint64
	// barGen counts the changes to the bar's status and layout, and barGate lists the bar's other inputs as last fitted.
	barGen   uint64
	barGate  barGate
	barWheel struct {
		dir      int
		acc      int
		last     time.Time
		switched time.Time
	}
	// sessions are this terminal's sessions as placed on the bar, sessionOpen opens one by its key, and sessionMore is the command that lists
	// them all.
	sessions    []sessionSpot
	sessionOpen func(key string) tea.Cmd
	sessionMore string
	// barDials and steadied keep the bar's dial rows from frame to frame: the dials with text, and the same dials padded to their widths.
	// barHidden has the dial keys that the last bar fit left out for want of room (BarHides).
	barDials, steadied []Segment
	barHidden          map[string]bool
	// sheetLanes has the bar's lanes as last made, and sheetNote has the waiting item's words that the first waiting sheet makes.
	sheetLanes map[*Workspace]Lane
	sheetNote  sheetNote
	// reshaped is true when the spaces, their cards, the card keys, the focus or the arrangement changed since Reshaped was last called.
	reshaped bool
	// direct skips rendering the composed uv.Buffer into ANSI text when the host reads Composed() cell lines directly.
	direct bool
}

// Configures the manager at construction
type Option func(*Model)

// Replaces the Blackwall palette
func WithTheme(t theme.Theme) Option {
	return func(m *Model) { m.SetTheme(t) }
}

// Sets the terminal window title
func WithWindowTitle(title string) Option {
	return func(m *Model) { m.title = title }
}

// Replaces the keymap keys are dispatched and legends painted from
func WithKeys(km *keys.Map) Option {
	return func(m *Model) { m.SetKeys(km) }
}

// New builds a manager with the Blackwall theme and a frame clock of 60 FPS while springs move and 12 FPS while a busy indicator runs.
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

// Starts the frame clock
func (m *Model) Init() tea.Cmd { return m.wake() }

// Update routes frames to the animation, keys to the focused card, and the mouse to the card under it.
func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	// Any message may change what shows, unless the handler below finds that it changed nothing. A message that did change something leaves
	// the screen owing a drawing until the next draw
	m.unmoved = false
	defer m.owe()
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.SetSize(msg.Width, msg.Height)
		return m, m.wake()
	case anim.FrameMsg:
		frame, ok := m.clock.Accept(msg)
		if !ok {
			// A frame from a schedule that a later schedule replaced changes nothing
			m.unmoved = true
			return m, nil
		}
		before := m.flow()
		moving := m.Advance(frame.DT)
		due := m.takeToastTick()
		// A spring comes to rest on its target on the first frame that reports nothing moving, which may move what shows by a shade or a
		// cell, so only a frame after one that moved nothing either is known to move nothing
		still := !moving && !m.moved
		m.moved = moving
		m.idle++
		if moving {
			m.idle = 0
		}
		// A frame that moved nothing, with no card on the stage asking for frames and the flow turning nothing that shows, draws what the
		// frame before it drew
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
		// A pointer moving over areas that do not react to it changes nothing visible, so it stays asleep unless a busy indicator is running
		if m.unmoved && !m.flow().busy {
			return m, cmd
		}
		return m, m.after(cmd)
	case tea.FocusMsg:
		m.blurred, m.focusSeen = false, true
		// The open tray shows the notifications that arrived while the terminal was away, so the user sees them now
		if m.tray.on {
			m.seeAll()
		}
		return m, tea.Batch(m.sendFocused(msg), m.wake())
	case tea.BlurMsg:
		m.blurred, m.focusSeen = true, true
		// The pointer is somewhere else now, so no toast waits for it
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
		// Only the last tick asked for counts, and it draws the arrival times again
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
		if c := msg.Addressee(); c != nil {
			c.Update(msg)
		}
		return m, nil
	}
	return m, m.after(m.broadcast(msg))
}

// Adds a frame request to a handler result when the clock had stopped, so input always repaints
func (m *Model) after(cmd tea.Cmd) tea.Cmd {
	// Input keeps the ambient frame flow running a while longer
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

// awake reports whether a card on the stage, the sheet shown in a card, or the overlay needs frames while nothing moves.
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

// Whether a card on the stage beats with an urgency, which keeps the frames coming at the idle rate however long nothing else moves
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

// flowLook lists what on screen follows the current frame flow: the gradient turn around the lit ring and the spinner frame for a working
// lane or waiting item, each -1 when nothing shows it, and whether something that changes with every frame shows, such as a beating
// urgency or the cascade. busy reports whether a busy indicator shows, which keeps the clock from resting.
type flowLook struct {
	turn, spin int
	live       bool
	busy       bool
}

// shows reports whether anything on screen follows the frame flow.
func (f flowLook) shows() bool { return f.live || f.turn >= 0 || f.spin >= 0 }

// flow returns what on screen follows the current frame flow. With motion off the flow stands still and nothing follows it.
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
	// A session that works turns its spinner, and one that waits on the user beats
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

// Wake starts the frame clock again when it stopped, for an app with a card that began to move without any input reaching the window
// manager.
func (m *Model) Wake() tea.Cmd {
	if !m.resting {
		return nil
	}
	return m.wake()
}

// Schedules a frame now and leaves the rest state
func (m *Model) wake() tea.Cmd {
	m.resting = false
	m.idle = 0
	return m.clock.Wake()
}

// Workspace shown on the stage
func (m *Model) Active() *Workspace {
	if m.active < 0 || m.active >= len(m.spaces) {
		return nil
	}
	return m.spaces[m.active]
}

// Index of the workspace shown on the stage
func (m *Model) ActiveIndex() int { return m.active }

// Workspaces in order
func (m *Model) Workspaces() []*Workspace { return append([]*Workspace(nil), m.spaces...) }

// Index of the workspace, -1 when it is not held
func (m *Model) IndexOf(ws *Workspace) int { return slices.Index(m.spaces, ws) }

// Adds a workspace tiling the cards in order with the first focused, showing it when it is the first workspace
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

// Switch shows workspace i. The stage slides toward it: the workspace on the stage slides a screen's width out to one side, and workspace
// i slides in from the other side, starting just out of sight since the stage has no side margin.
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
		cmds = append(cmds, m.send(ws.focus, FocusMsg{Focused: true}))
	}
	m.retarget(ws)
	m.layoutBar()
	return tea.Batch(append(cmds, m.wake())...)
}

// Drops workspace i and its cards, showing a neighbor when it was on the stage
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

// Open opens the card in the workspace, tiled or floating, whichever the card requests, or focuses the open card with the same key.
func (m *Model) Open(ws *Workspace, c Card) tea.Cmd { return m.OpenFrom(ws, c, Box{}) }

// Opens the card the way Open does, growing it out of the origin box when one is given
func (m *Model) OpenFrom(ws *Workspace, c Card, origin Box) tea.Cmd {
	if ws == nil || c == nil {
		return nil
	}
	if have := ws.find(keyOf(c)); have != nil {
		if g, grouped := have.card.(*Tabs); grouped && keyOf(g) != keyOf(c) {
			if held := g.held(keyOf(c)); held != nil {
				have.dirty = true
				return tea.Batch(g.Select(slices.Index(g.cards, held)), m.focusEntry(have))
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

// adopt places a new card in the workspace, floating or tiled, whichever the card requests, and grows it from the origin box.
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

// trimFloats closes the oldest floats when the workspace float pile grew past maxFloatPile. Each float closes like any closed card and
// receives a ClosedMsg, so no float is dropped while it still runs work that it started.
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

// Opens the card in the workspace on the stage
func (m *Model) OpenHere(c Card) tea.Cmd { return m.Open(m.Active(), c) }

// Closes the card wherever it is open, a tab leaving its group
func (m *Model) Close(c Card) tea.Cmd {
	if e, g := m.groupOf(c); g != nil {
		return m.closeTab(e, g, c)
	}
	if e := m.entryOf(c); e != nil {
		return m.closeEntry(e)
	}
	return nil
}

// Closes the focused card when it allows closing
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

// Focus focuses the card, switches to its space when it is in another space, and shows its tab when the card is a tab in a group.
func (m *Model) Focus(c Card) tea.Cmd {
	e := m.entryOf(c)
	if e == nil {
		return nil
	}
	var cmds []tea.Cmd
	if g, grouped := e.card.(*Tabs); grouped && e.card != c {
		if i := slices.Index(g.cards, c); i >= 0 && i != g.active {
			e.dirty = true
			cmds = append(cmds, g.Select(i))
		}
	}
	return tea.Batch(append(cmds, m.focusEntry(e))...)
}

// Opens the card on the stage, or focuses the card with its key wherever that one is open
func (m *Model) OpenOrFocus(c Card) tea.Cmd {
	if c == nil {
		return nil
	}
	if have, _ := m.Find(keyOf(c)); have != nil {
		return m.Focus(have)
	}
	return m.Open(m.Active(), c)
}

// Replace puts next where old was: the same frame, tab, space and focus, and old receives a ClosedMsg. When a card with next's key is
// already open, that card gets the focus instead and old stays. When old is open nowhere, next opens on the stage.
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

// Reshaped reports whether the spaces, their cards, the card keys, the focus or the arrangement changed since the last call.
func (m *Model) Reshaped() bool {
	changed := m.reshaped
	m.reshaped = false
	return changed
}

// Notes that a card's key or the state it keeps between runs changed, so the layout is kept again
func (m *Model) LayoutChanged() { m.reshape() }

// Notes that the spaces, their cards, the focus or the arrangement changed: the layout is kept again and the bar fitted again
func (m *Model) reshape() {
	m.reshaped = true
	m.barGen++
}

// Pointer returns the screen cell and the time from the last terminal pointer report. It returns false while the terminal is not asked to
// report every move, or before the first report.
func (m *Model) Pointer() (x, y int, at time.Time, ok bool) {
	if m.mouse != tea.MouseModeAllMotion || m.pointer.at.IsZero() {
		return 0, 0, time.Time{}, false
	}
	return m.pointer.x, m.pointer.y, m.pointer.at, true
}

// ToastRegion returns the screen box around the live toasts' frames at their resting places, from the first toast's top to the last
// toast's bottom, and false while no live toast shows.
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
	// The region is cut where the bar and the screen's sides end
	x0, y0 := max(out.X, 0), max(out.Y, barHeight)
	x1, y1 := min(out.X+out.W, m.width), min(out.Y+out.H, m.height)
	return Box{X: x0, Y: y0, W: max(x1-x0, 0), H: max(y1-y0, 0)}, true
}

// Find returns the card with the key and the workspace holding it, including a card that is a tab in a group.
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

// Reports whether a card with the key is open anywhere
func (m *Model) Has(key string) bool {
	c, _ := m.Find(key)
	return c != nil
}

// Card with the input focus on the stage
func (m *Model) Focused() Card {
	if e := m.focused(); e != nil {
		return e.card
	}
	return nil
}

// Workspace holding the card, nil when it is not open
func (m *Model) WorkspaceOf(c Card) *Workspace {
	if e := m.entryOf(c); e != nil {
		return e.ws
	}
	return nil
}

// HasOverlay reports whether an overlay (such as Settings, Palette, or a modal dialog) is currently shown over the stage.
func (m *Model) HasOverlay() bool { return m.overlay != nil }

// Covered reports whether the card is out of view on its workspace: a tile behind another card zoomed to fill the stage, or a tab that its
// group does not show.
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

// Moves focus to the nearest tile in the direction, floats first stepping back to the tiles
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
	// A zoomed window gives the space back first, as moving to the next window does, the neighbor found in the layout under it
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

// Cycle moves focus k steps through the stage tiles and floats, wrapping at both ends.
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

// floatStepX and floatStepY are the columns and rows a move key nudges a floating window by.
const floatStepX, floatStepY = 4, 2

// Move trades the focused tile with its neighbor in the direction, or nudges a floating window by floatStepX columns or floatStepY rows.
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

// Trades the focused tile with the master, or the master with the first stack tile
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

// Fills the stage with the focused card or gives the stage back
func (m *Model) ToggleZoom() tea.Cmd {
	ws := m.Active()
	e := m.focused()
	if ws == nil || e == nil {
		return nil
	}
	return m.setZoom(e, ws.zoom != e)
}

// Floats the focused tile or tiles the focused float
func (m *Model) ToggleFloat() tea.Cmd {
	e := m.focused()
	if e == nil {
		return nil
	}
	return m.setFloat(e, !e.floating)
}

// Resize changes the stage's master share by delta, or the split that cut the focused tile off. A change that would take a window under
// its minimum size stops at that size, and a change that can't move the cut at all rattles the window.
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

// Flips the cut that holds the focused tile between side by side and stacked
func (m *Model) FlipSplit() tea.Cmd {
	ws := m.Active()
	e := m.focused()
	if ws == nil || e == nil || ws.mode != Dwindle || !ws.flipSplit(e) {
		return m.nudge()
	}
	m.retarget(ws)
	return m.wake()
}

// SetMainCount changes how many tiles the main area in the master arrangement contains.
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

// Switches the workspace on the stage to an arrangement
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

// stage returns the box every window sits in: the full width of the screen under the bar, inside the blank rows above and below.
func (m *Model) stage() Box {
	top, bottom := m.margins()
	return Box{0, top, m.width, max(m.stageHeight()-top-bottom, 0)}
}

// margins returns the blank rows above and below the stage, space.InsetY each. The rows above part the bar's text from the top edges of
// the windows, so they stay at every height. The rows below are given up on a terminal of compactRows rows or fewer, and on one too short
// to fit a minimum frame with them, since nothing lies under the stage. The stage has no side margin.
func (m *Model) margins() (top, bottom int) {
	room := m.stageHeight()
	top = min(space.InsetY, room)
	if m.height > compactRows && room-top-space.InsetY >= m.grid().minH {
		bottom = space.InsetY
	}
	return top, bottom
}

// edgeX returns the columns the bar's first and last pieces, the toasts and the tray keep from the screen's sides: edgeLead, the columns a
// frame's top edge keeps before its first piece and after its last, so the bar lines up with the top edge of a window spanning the screen.
func (m *Model) edgeX() int { return edgeLead }

// toastTop returns the screen row where the first toast starts: one row below the window top border, so toasts never slice across
// headers or close marks.
func (m *Model) toastTop() int {
	top, _ := m.margins()
	return min(barHeight+top+1, max(m.height-1, barHeight))
}

// gap is the number of blank columns between windows side by side and the number of blank rows between windows one over the other.
type gap struct {
	x, y int
}

// gaps returns the space between two windows on the stage, the same as a frame's inset so that every gap reads alike.
func (m *Model) gaps() gap { return gap{x: m.insetX(), y: space.InsetY} }

// grid returns the gap between windows and the minimum sizes the layout gives them on this terminal, with the compact inset on a narrow one.
func (m *Model) grid() grid { return grid{gap: m.gaps(), minimums: minimumsAt(m.insetX())} }

// insetX returns the number of blank columns between a vertical line and the content beside it, fewer on a narrow terminal.
func (m *Model) insetX() int { return space.InsetXAt(m.width) }

// Switches the workspace on the stage between the master and dwindle arrangements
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

// Returns the master share, every split and every stack weight to their defaults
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

// Master share of the stage the workspace on the stage uses
func (m *Model) Ratio() float64 {
	if ws := m.Active(); ws != nil {
		return ws.ratio
	}
	return m.ratio
}

// Attention lights the card frame with an urgency until the card is focused. Calm turns the light off.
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
	// A ring with one color, or with identical stops, is the same color all the way round, so the manager does not keep a gradient per length
	// for it, and the flow does not turn it
	m.flowing = !t.Plain && len(t.Ring) > 1 && slices.ContainsFunc(t.Ring[1:], func(c color.Color) bool { return c != t.Ring[0] })
	m.stillRing = []color.Color{t.Ice}
	if !t.Plain && len(t.Ring) > 0 && t.Ring[0] != nil {
		m.stillRing = []color.Color{t.Ring[0]}
	}
	// Every card is drawn again and tinted again, because the theme surface and text colors are laid into its content even where its own
	// view reads the same. The palettes and tab groups that the manager made paint with the theme themselves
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

// owe runs when a message handler ends, and marks the screen as owing a drawing unless the message changed nothing that shows.
func (m *Model) owe() {
	if !m.unmoved {
		m.owed = true
	}
}

// Draws every card again on the next render, for state they show that changed outside them
func (m *Model) Repaint() {
	m.owed = true
	m.each(func(e *entry) { e.dirty = true })
}

// Redraw draws the screen again on the next render with the card drawings unchanged. It serves window manager chrome around the cards
// that changed outside any message to the manager, such as the readout on the bar.
func (m *Model) Redraw() { m.owed = true }

// Touch draws the card, or the card holding it, again on the next render, and no other card. It serves content that changed outside any
// message to the card, such as the results of work done only for that card. When the card is no longer on screen anywhere, no card is
// drawn again.
func (m *Model) Touch(c Card) tea.Cmd {
	e := m.entryOf(c)
	if e == nil {
		e = m.sheetEntry(c)
	}
	if e == nil {
		e = m.overlayOf(c)
	}
	// The screen is drawn again either way, because the work may have changed what the window manager draws itself
	m.owed = true
	if e == nil {
		return nil
	}
	e.dirty = true
	return m.after(nil)
}

// each visits every entry in the manager: the cards in every workspace with the sheets waiting in them, the overlay, the overlays that it
// covers and the overlay on its way out.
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

// Scales every animation, zero snapping layouts, decodes and the focus ring into place
func (m *Model) SetMotion(scale float64) {
	m.motion = min(max(scale, 0), 1)
	if m.motion == 0 {
		m.snap()
	}
}

// SetCascade turns on or off the comet that runs around the focused card frame. The comet shows while motion is on and the theme is not
// plain.
func (m *Model) SetCascade(on bool) {
	if m.cascade != on {
		m.cascade = on
		m.owed = true
	}
}

// SetDirect toggles skipping ANSI text serialization in View when the terminal renderer consumes Composed() cell lines directly.
func (m *Model) SetDirect(on bool) { m.direct = on }

// SetStatus reports what the program does to the terminal through the Program Status Protocol, and nil clears the status. Each report
// replaces the previous report in full, so a report that stays the same changes nothing.
func (m *Model) SetStatus(ps *tea.ProgramStatus) {
	if ps == nil && m.status == nil || ps != nil && m.status != nil && *ps == *m.status {
		return
	}
	m.status = ps
	m.owed = true
}

// Sets the terminal's title, drawn with the next frame when it changed
func (m *Model) SetWindowTitle(title string) {
	if m.title != title {
		m.title = title
		m.owed = true
	}
}

// SetBar supplies what the bar shows each frame: the lane for every workspace, the waiting item and the dials.
func (m *Model) SetBar(fn func() Status) { m.report = fn }

// Actions an empty stage invites with, each shown with its key and label while bound
func (m *Model) SetEmptyHints(ids ...string) { m.empty = ids }

// Frames a size change has to settle for before cards draw themselves at their new size
const resizeHold = 6

// SetSize resizes the stage and snaps placed cards to their new boxes, which keep their drawing while more sizes may follow. The toasts
// take their places at the new size.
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
	// The toasts take their places at the new width at once, and those the screen has no more room for leave
	m.stackToasts()
	for _, t := range m.toasts {
		t.y.Snap()
	}
	m.crowdToasts()
}

// Screen size the manager was last given
func (m *Model) Size() (int, int) { return m.width, m.height }

// Reports whether the screen changed size a few frames ago, while more size changes may follow
func (m *Model) settling() bool { return m.hold > 0 }

func (m *Model) stageHeight() int { return max(m.height-barHeight, 0) }

func (m *Model) focused() *entry {
	ws := m.Active()
	if ws == nil {
		return nil
	}
	return ws.focus
}

// overlayOf returns the overlay on top, or an overlay held beneath it, that is the card or contains it, such as a dialog with views
// stacked in it. It returns nil when no overlay matches.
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

// Moves focus to the entry, switching to its workspace and raising it when it floats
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
	cmds = append(cmds, m.send(e, FocusMsg{Focused: true}))
	return tea.Batch(append(cmds, m.wake())...)
}

// Starts the pop out of an entry, dropping it once the motion settles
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
			if ws == m.Active() {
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

// Entry that takes focus when gone closes, the top float, otherwise the nearest tile below before above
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

// Removes a closed entry from its workspace and lays the rest out again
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

// floatBox returns the opening box for a float inside the stage: the card's size plus the border and inset, or 90% of its previous tile
// frame, and never under the minimum frame while the stage has room for one. It is centered on that frame, or on the stage for a float with
// no frame before, an odd leftover column going to the right and an odd leftover row going below, and clamped inside the stage. It records
// the card's size in the entry's fit.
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

// clampIn moves and shrinks the box to fit inside the area, but never below 4 by 3 cells, the smallest frame with a ring.
func clampIn(b, area Box) Box {
	b.W, b.H = min(max(b.W, 4), max(area.W, 4)), min(max(b.H, 3), max(area.H, 3))
	b.X = min(max(b.X, area.X), max(area.X+area.W-b.W, area.X))
	b.Y = min(max(b.Y, area.Y), max(area.Y+area.H-b.H, area.Y))
	return b
}

// retarget computes the workspace's resting boxes again, the windows gaps() apart inside the stage, and starts new cards from where they
// pop in.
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
	// A zoomed window fills the stage, keeping the blank rows above and below it that every window keeps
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

// aim points the entry frame at its box, grows it from its origin when the entry is new and shrinks it when the entry is closing.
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

// Moves every placed card straight to its resting box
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

// Rattles the overlay or the focused frame sideways so an impossible action is felt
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

// letGo releases any carried card so it springs back into its slot, ends an edge resize, and ends a drag that a card grabbed. That card
// gets the missed release at the pointer's last cell. It returns the card's command for the release.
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

// pointAt tells the content under the pointer where the pointer is, in that content's cells, tells the content that the pointer left,
// and reports whether either look changed. Only a content with a changed look is drawn again. A nil entry means that the pointer is over
// no content.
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

// unpoint forgets an entry that leaves the screen as the content under the pointer and as the content holding a drag, so neither the
// pointer nor a drag reaches it any longer. The card puts its light out and releases its held control, so it shows neither when it comes
// back, like a dialog kept beneath another.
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

// pointedAt returns the content under a stage point and the point in that content's cells: a sheet's content where the card shows a sheet
// there, otherwise the card's content. It returns nil over a frame's border or inset, over a sheet's border or inset, and over a frame
// that shows only its glyph chip.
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
	// A tab group that shows another tab after the message, such as after a click on its strip, keeps the layout again
	shown := -1
	if g, grouped := e.card.(*Tabs); grouped {
		shown = g.active
	}
	// A card that put another card in its place while it handled the message, like Replace does, stays replaced
	was := e.card
	c, cmd := was.Update(msg)
	if c != nil && e.card == was {
		e.card = c
	}
	if g, grouped := e.card.(*Tabs); grouped && g.active != shown {
		m.reshape()
	}
	e.dirty = true
	return cmd
}

// Delivers a message to the overlay when one is up and otherwise to the focused card
func (m *Model) sendFocused(msg tea.Msg) tea.Cmd {
	if m.overlay != nil {
		return m.send(m.overlay, msg)
	}
	if e := m.focused(); e != nil {
		return m.send(e, msg)
	}
	return nil
}

// Delivers a message to every card in every workspace with the sheets waiting in them, the overlay and the overlays it covers, which show
// again once it closes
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

// Moves an open card into another workspace, popping it in there with the focus
func (m *Model) relocate(e *entry, ws *Workspace) tea.Cmd {
	cmds := append(m.carry(e, ws), m.focusEntry(e))
	return tea.Batch(append(cmds, m.wake())...)
}

// carry takes an open card out of its workspace and pops it into another workspace, and passes the old focus to the next entry.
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

// Opens a workspace the way the app's workspace.new command does, nudging when none is registered
func (m *Model) NewWorkspace() tea.Cmd {
	if cmd := m.Run("workspace.new"); cmd != nil {
		return cmd
	}
	return m.nudge()
}

// Closes the workspace on the stage through the app's workspace.close command, otherwise directly
func (m *Model) CloseWorkspace() tea.Cmd {
	if c, ok := m.command("workspace.close"); ok {
		if !c.Ready() {
			return m.nudge()
		}
		return c.Run()
	}
	return m.RemoveWorkspace(m.active)
}

// Advance moves every animation forward by dt seconds and reports whether anything on screen is still moving. The cards in workspaces off
// the stage move too, without counting.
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

// stepWorkspace steps the slide and every card in a workspace, and drops cards with a settled pop out.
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
		// The sheet shown in a card animates as well, such as a spinner beside pending work
		if s := showing(e); s != nil {
			moving = m.animate(s, dt) || moving
		}
		if e.closing && e.open.Settled() && e.open.Pos < 0.01 {
			m.drop(e)
		}
	}
	return moving
}

// animateCards keeps the cards in an off-stage workspace in step so they are idle when shown again. A card closed there leaves at once
// because no user sees it pop out. That workspace does not show, so it does not keep the clock going.
func (m *Model) animateCards(ws *Workspace, dt float64) {
	for _, e := range ws.entries() {
		if e.closing {
			m.drop(e)
			continue
		}
		m.animate(e, dt)
	}
}

// Steps the card's own motion when it has any, repainting it and keeping the clock going when its view changed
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

// Reports whether the entry is a tile covered by another card filling its stage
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
	// The fades are drawn in a few shades and rest once they show the target shade, and the rattle shows in whole cells and rests once it
	// can no longer move the frame by a cell. An urgency beats with the frame flow, which beating keeps going without counting it as
	// motion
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
