package wm

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
)

// region identifies which part of a frame is under the pointer. rPad is inside the border outside the content rect.
type region int

const (
	rNone region = iota
	rContent
	rTitle
	rLeft
	rRight
	rBottom
	rClose
	rPad
)

// closeW is the column width of the top-border close button (glyph plus 1-cell side padding).
const closeW = 3

// closeX returns the starting column of the close button near the right edge of f.
func closeX(f Box) int { return f.X + f.W - edgeLead - 1 - closeW }

// closeFits reports whether a w-column top border fits the close button and edge padding.
func closeFits(w int) bool { return w >= closeW+2+2*edgeLead }

// closeShows reports whether a w-column top border has room for the close button (after reserving title space if titled).
func closeShows(w int, titled bool) bool {
	if titled {
		return w >= frameTitleW+edgeGap+closeW+2
	}
	return closeFits(w)
}

// closes reports whether e displays a close button (closable stage windows and non-palette overlays).
func (m *Model) closes(e *entry) bool {
	_, palette := e.card.(*Palette)
	return closable(e.card) && (e.ws != nil || (e == m.overlay || e == m.parting) && !palette)
}

// regionIn returns the frame region at stage point (x, y), distinguishing rContent from rPad and hiding rClose when absent.
func (m *Model) regionIn(e *entry, x, y int) region {
	f := e.frame()
	reg := regionOf(f, x, y)
	// Treat rClose as rTitle when no close button is rendered.
	if reg == rClose && (!m.shows(e, f) || !m.closes(e) || !closeShows(f.W, e.card.Title() != "")) {
		return rTitle
	}
	if reg != rContent {
		return reg
	}
	if !m.shows(e, f) || !m.contentRect(f).contains(x, y) {
		return rPad
	}
	return rContent
}

// regionOf returns the raw frame region at (x, y), treating the entire interior as rContent.
func regionOf(f Box, x, y int) region {
	switch {
	case !f.contains(x, y):
		return rNone
	case y == f.Y && x >= closeX(f) && x < closeX(f)+closeW && closeFits(f.W):
		return rClose
	case y == f.Y:
		return rTitle
	case y == f.Y+f.H-1:
		return rBottom
	case x == f.X:
		return rLeft
	case x == f.X+f.W-1:
		return rRight
	}
	return rContent
}

// handleKey dispatches bound keymap actions for the overlay or focused card, or forwards unhandled key presses.
func (m *Model) handleKey(msg tea.KeyPressMsg) tea.Cmd {
	target := m.overlay
	if target == nil {
		target = m.focused()
	}
	// Bare modifier presses preserve active selections and are forwarded only to Raw cards.
	if keys.IsModifier(msg) {
		if m.leader.on || target == nil || !raw(target.card) {
			m.unmoved = true
			return nil
		}
		if target == m.overlay {
			if held, tick := m.overlayHeld(target); held {
				return tick
			}
		} else if s := m.sheetLive(target); s != nil && m.armed(s) {
			if !raw(s.card) {
				m.unmoved = true
				return nil
			}
			target = s
		}
		return m.send(target, msg)
	}
	if m.sel != nil && m.sel.moved && slices.Contains(m.keys.Lookup([]string{keys.Global}, msg), "interrupt") {
		return m.endSelection()
	}
	m.sel = nil
	if m.leader.on {
		return m.leaderKey(target, msg)
	}
	if m.startsLeader(target, msg) {
		m.leader.key, m.leader.top = msg, 0
		m.leader.grip.Drop()
		return m.beginLeader(target)
	}
	// An open notification tray intercepts close and list-scroll keys; other keys pass through.
	if m.tray.on {
		if cmd, ok := m.trayKey(msg); ok {
			return cmd
		}
	}
	// Pressing the palette key again in an empty palette dismisses it and forwards the key to an underlying Raw card.
	if p, open := m.Overlay().(*Palette); open && p.Query() == "" && slices.Contains(m.keys.Lookup([]string{keys.Global}, msg), "palette") {
		under := m.focused()
		if under != nil && raw(under.card) {
			return tea.Batch(m.Dismiss(), m.send(under, msg))
		}
		return m.Dismiss()
	}
	if target == nil {
		if cmd, ok := m.dispatch(&entry{card: blank{}}, msg); ok {
			return cmd
		}
		return nil
	}
	var guard tea.Cmd
	// Route keys to the armed sheet if visible; otherwise forward to the card and extend the burst guard.
	switch s := m.sheetLive(target); {
	case target == m.overlay:
		if held, tick := m.overlayHeld(target); held {
			return tick
		}
	case s != nil && m.armed(s):
		target = s
	case s != nil:
		// Typing into the host card resets the sheet burst guard timer.
		s.lastKey = m.now()
		guard = tea.Batch(sheetTick(sheetBurstGap), m.wake())
	}
	if cmd, ok := m.button(target, msg); ok {
		return tea.Batch(guard, cmd)
	}
	if cmd, ok := m.dispatch(target, msg); ok {
		return tea.Batch(guard, cmd)
	}
	return tea.Batch(guard, m.send(target, msg))
}

// button handles bottom-border hint buttons: explicit/numbered keys fire immediately, tab/shift+tab (and left/right outside text
// contexts) cycle selection, and enter activates the selected button.
func (m *Model) button(target *entry, msg tea.KeyPressMsg) (tea.Cmd, bool) {
	// Raw cards handle enter and tab directly.
	if raw(target.card) {
		return nil, false
	}
	if id, ok := m.pressed(target, msg); ok {
		target.button = 0
		return tea.Batch(m.fireAt(target, id), m.wake()), true
	}
	n := len(target.buttons)
	step := 0
	switch msg.String() {
	case "enter":
		if n == 0 || target.button >= n {
			return nil, false
		}
		if target.button == 0 && m.binds(target, msg) {
			return nil, false
		}
		id := target.buttons[target.button]
		target.button = 0
		return tea.Batch(m.fireAt(target, id), m.wake()), true
	case "tab":
		step = 1
	case "shift+tab":
		step = -1
	case "right":
		if !slices.Contains(contextsOf(target.card), keys.Text) {
			step = 1
		}
	case "left":
		if !slices.Contains(contextsOf(target.card), keys.Text) {
			step = -1
		}
	}
	if step == 0 || n < 2 || m.binds(target, msg) {
		if step == 0 {
			target.button = 0
		}
		return nil, false
	}
	target.button = (target.button + step + n) % n
	target.dirty = true
	return m.wake(), true
}

// binds reports whether msg matches an answered action in target's non-global contexts.
func (m *Model) binds(target *entry, msg tea.KeyPressMsg) bool { return m.bound(target, msg) != "" }

// bound returns the first answered action in target's non-global contexts matching msg, or "".
func (m *Model) bound(target *entry, msg tea.KeyPressMsg) string {
	ctxs := contextsOf(target.card)
	for _, id := range m.keys.Lookup(ctxs, msg) {
		if a, ok := m.keys.Action(id); ok && a.Context != keys.Global && slices.Contains(ctxs, a.Context) && answers(target.card, id) {
			return id
		}
	}
	return ""
}

// blank is a placeholder card for an empty stage so global keybindings still dispatch.
type blank struct{}

func (blank) Title() string                  { return "" }
func (blank) Init() tea.Cmd                  { return nil }
func (blank) Update(tea.Msg) (Card, tea.Cmd) { return blank{}, nil }
func (blank) View(int, int) string           { return "" }

// handleMouse routes mouse events through leader sheet, notifications, overlay, bar, and stage cards.
func (m *Model) handleMouse(msg tea.MouseMsg) tea.Cmd {
	msg = m.composedMouse(msg)
	// Leader sheet handles scrollbar and wheel events; any other click closes leader mode.
	if m.leader.on {
		if cmd, done := m.leaderMouse(msg); done {
			mo := msg.Mouse()
			m.pointer.x, m.pointer.y, m.pointer.at = mo.X, mo.Y, m.now()
			return cmd
		}
	}
	if _, click := msg.(tea.MouseClickMsg); click && m.leader.on {
		m.leader.on = false
	}
	mo := msg.Mouse()
	m.pointer.x, m.pointer.y, m.pointer.at = mo.X, mo.Y, m.now()
	lit := m.hoverToasts()
	lit = m.hoverTray(mo.X, mo.Y) || lit
	cmd := m.routeMouse(msg)
	if lit {
		m.unmoved = false
		cmd = tea.Batch(cmd, m.armToasts())
	}
	return cmd
}

// routeMouse dispatches a mouse event to the topmost target under the pointer.
func (m *Model) routeMouse(msg tea.MouseMsg) tea.Cmd {
	mo := msg.Mouse()
	sx, sy := mo.X, mo.Y-barHeight
	if cmd, done := m.notifyMouse(msg); done {
		return cmd
	}
	if m.overlay != nil {
		hot := m.hot
		cmd := m.overlayMouse(msg, sx, sy)
		if m.hot != hot {
			m.unmoved = false
		}
		return cmd
	}
	switch msg := msg.(type) {
	case tea.MouseMotionMsg:
		return m.motion_(mo, sx, sy)
	case tea.MouseClickMsg:
		return m.press(msg, sx, sy)
	case tea.MouseReleaseMsg:
		return m.release(msg, sx, sy)
	case tea.MouseWheelMsg:
		if mo.Y < barHeight {
			spot := m.barAt(mo.X)
			if len(m.spaces) <= 1 || (spot.kind != barChip && spot.kind != barNew && spot.kind != barClose) {
				return nil
			}
			dir := 0
			switch msg.Button {
			case tea.MouseWheelDown, tea.MouseWheelRight:
				dir = 1
			case tea.MouseWheelUp, tea.MouseWheelLeft:
				dir = -1
			default:
				return nil
			}
			now := m.now()
			if dir != m.barWheel.dir {
				if now.Sub(m.barWheel.last) > 40*time.Millisecond {
					m.barWheel.switched = time.Time{}
				}
				m.barWheel.dir = dir
				m.barWheel.acc = 0
			} else if now.Sub(m.barWheel.last) > 250*time.Millisecond {
				m.barWheel.acc = 0
			}
			m.barWheel.last = now
			if !m.barWheel.switched.IsZero() && now.Sub(m.barWheel.switched) < 180*time.Millisecond {
				return nil
			}
			m.barWheel.acc++
			if m.barWheel.acc < 2 && !m.barWheel.switched.IsZero() && now.Sub(m.barWheel.switched) < 350*time.Millisecond {
				return nil
			}
			m.barWheel.acc = 0
			m.barWheel.switched = now
			return m.Switch(min(max(m.active+dir, 0), len(m.spaces)-1))
		}
		if ws := m.Active(); ws != nil {
			if e := ws.at(sx, sy); e != nil {
				if cmd, on := m.sheetWheel(e, msg, sx, sy); on {
					return cmd
				}
				return m.forward(e, msg)
			}
		}
	}
	return nil
}

// WheelPasser lets an overlay pass outside wheel events through to the underlying card.
type WheelPasser interface {
	PassesWheel() bool
}

// overlayMouse updates Hoverer state and routes mouse events to the active overlay (or bell).
func (m *Model) overlayMouse(msg tea.MouseMsg, sx, sy int) tea.Cmd {
	mo := msg.Mouse()
	if _, moved := msg.(tea.MouseMotionMsg); !moved || mo.Button != tea.MouseNone {
		return m.overlayRoute(msg, sx, sy, false)
	}
	var pointed *entry
	px, py := 0, 0
	if mo.Y >= barHeight && m.regionIn(m.overlay, sx, sy) == rContent {
		c := m.contentRect(m.overlay.frame())
		pointed, px, py = m.overlay, sx-c.X, sy-c.Y
	}
	lit := m.pointAt(pointed, px, py)
	_, hovers := m.overlay.card.(Hoverer)
	_, palette := m.overlay.card.(*Palette)
	cmd := m.overlayRoute(msg, sx, sy, hovers && !palette && !tracks(m.overlay.card))
	if lit {
		m.unmoved = false
		return tea.Batch(cmd, m.wake())
	}
	return cmd
}

// overlayRoute dispatches mouse events to the overlay, bar bell, or outside dismiss/wheel targets; lights suppresses bare motion forwarding.
func (m *Model) overlayRoute(msg tea.MouseMsg, sx, sy int, lights bool) tea.Cmd {
	// Suppress redraws on bare pointer motion unless it affects overlay hover state.
	_, moved := msg.(tea.MouseMotionMsg)
	if mo := msg.Mouse(); mo.Y < barHeight && m.barAt(mo.X).kind == barBell {
		m.hot = barSpot{kind: barBell}
		if click, ok := msg.(tea.MouseClickMsg); ok && click.Button == tea.MouseLeft {
			return m.ToggleTray()
		}
		m.unmoved = true
		return nil
	}
	if m.hot.kind == barBell {
		m.hot = barSpot{}
	}
	if m.docked() != nil && msg.Mouse().Y < barHeight && m.barAt(msg.Mouse().X).kind == barField {
		m.unmoved = moved
		return nil
	}
	f := m.overlay.frame()
	// Top border handles close clicks and Backer title clicks.
	if reg := regionOf(f, sx, sy); reg == rClose || reg == rTitle {
		closes := m.regionIn(m.overlay, sx, sy) == rClose
		switch msg := msg.(type) {
		case tea.MouseMotionMsg:
			if hot := closes; hot != (m.hover == m.overlay && m.hoverEdge == rClose) {
				m.hover, m.hoverEdge = nil, rNone
				if hot {
					m.hover, m.hoverEdge = m.overlay, rClose
				}
				return m.wake()
			}
			m.unmoved = true
		case tea.MouseClickMsg:
			if msg.Button != tea.MouseLeft {
				return nil
			}
			if closes {
				return m.Dismiss()
			}
			if b, steps := m.overlay.card.(Backer); steps && b.Back() {
				m.overlay.dirty = true
				return m.wake()
			}
		}
		return nil
	}
	left := m.hover == m.overlay
	if left {
		m.hover, m.hoverEdge = nil, rNone
	}
	if !f.contains(sx, sy) {
		switch msg := msg.(type) {
		case tea.MouseClickMsg:
			if !sticky(m.overlay) {
				return m.Dismiss()
			}
		case tea.MouseWheelMsg:
			if p, passes := m.overlay.card.(WheelPasser); passes && p.PassesWheel() && msg.Mouse().Y >= barHeight {
				if ws := m.Active(); ws != nil {
					if e := ws.at(sx, sy); e != nil {
						if cmd, on := m.sheetWheel(e, msg, sx, sy); on {
							return cmd
						}
						return m.forward(e, msg)
					}
				}
			}
		// Continue grabbed drags and releases even outside the overlay frame.
		case tea.MouseReleaseMsg:
			return m.forward(m.overlay, msg)
		case tea.MouseMotionMsg:
			if msg.Button != tea.MouseNone {
				return m.forward(m.overlay, msg)
			}
		}
		m.unmoved = moved && !left
		return nil
	}
	reg := m.regionIn(m.overlay, sx, sy)
	if click, ok := msg.(tea.MouseClickMsg); ok && click.Button == tea.MouseLeft && reg == rBottom {
		if id := m.hintAt(m.overlay, sx); id != "" {
			return m.fireAt(m.overlay, id)
		}
	}
	// Ignore clicks arriving during the initial guard window of a Guarded overlay.
	if _, click := msg.(tea.MouseClickMsg); click && m.guards(m.overlay) && m.now().Sub(m.overlay.shownAt) < SheetArmDelay {
		return nil
	}
	// Forward clicks and bare motion only inside rContent; wheel and drag events pass anywhere inside the frame.
	if reg != rContent {
		switch msg := msg.(type) {
		case tea.MouseClickMsg:
			return nil
		case tea.MouseMotionMsg:
			if msg.Button == tea.MouseNone {
				m.unmoved = !left
				return nil
			}
		}
	}
	// Avoid marking the palette dirty on motion that neither moves selection nor scrolls.
	if p, palette := m.overlay.card.(*Palette); palette && moved {
		e, sel, top, dirty := m.overlay, p.sel, p.top, m.overlay.dirty
		cmd := m.forward(e, msg)
		if cmd == nil && !left && e.card == p && p.sel == sel && p.top == top {
			e.dirty, m.unmoved = dirty, true
		}
		return cmd
	}
	if lights {
		m.unmoved = !left
		return nil
	}
	return m.forward(m.overlay, msg)
}

// forward translates msg to content coordinates and delivers it to e (clamping wheel events to content bounds).
func (m *Model) forward(e *entry, msg tea.MouseMsg) tea.Cmd {
	c, shows := m.contentOf(e)
	mo := msg.Mouse()
	mo.X -= c.X
	mo.Y -= c.Y + barHeight
	if _, wheel := msg.(tea.MouseWheelMsg); wheel {
		if !shows {
			return nil
		}
		mo.X, mo.Y = min(max(mo.X, 0), max(c.W-1, 0)), min(max(mo.Y, 0), max(c.H-1, 0))
	}
	// Let the overflow scroller handle scrollbar/wheel events before shifting Y by scroll offset.
	if cmd, took := m.overMouse(e, msg, mo.X, mo.Y); took {
		return cmd
	}
	if e.over.on {
		mo.Y += e.over.top
	}
	return m.send(e, relocate(msg, mo))
}

// grabsAt reports whether content cell (x, y) hits the overflow scrollbar thumb or a card Grabber.
func (m *Model) grabsAt(e *entry, x, y int) bool {
	if o := &e.over; o.on {
		if o.onRail(x, y) {
			return o.bar().OnTrack(y)
		}
		y += o.top
	}
	return grabs(e.card, x, y)
}

// hoverAt updates overflow scrollbar and card Hoverer state at content cell (x, y), returning true if visuals changed.
func (m *Model) hoverAt(e *entry, x, y int) bool {
	o := &e.over
	lit := false
	if o.on {
		on := x >= 0 && o.onRail(x, y)
		lit = o.grip.Hover(o.bar(), y, on)
		switch {
		case on:
			x, y = -1, -1
		case x >= 0:
			y += o.top
		}
	}
	return hover(e.card, x, y) || lit
}

// contentOf returns the stage content rect for e (or its host sheet area) and whether content is visible.
func (m *Model) contentOf(e *entry) (Box, bool) {
	if e.host != nil {
		sf, ok := m.sheetAt(e.host)
		return sf.inner, ok && sf.shows && showing(e.host) == e
	}
	f := e.frame()
	return m.contentRect(f), m.shows(e, f)
}

// relocate returns a copy of msg with updated mouse coordinates from mo.
func relocate(msg tea.MouseMsg, mo tea.Mouse) tea.Msg {
	switch msg.(type) {
	case tea.MouseClickMsg:
		return tea.MouseClickMsg(mo)
	case tea.MouseReleaseMsg:
		return tea.MouseReleaseMsg(mo)
	case tea.MouseWheelMsg:
		return tea.MouseWheelMsg(mo)
	}
	return tea.MouseMotionMsg(mo)
}

// motion_ handles pointer motion for active resizes, drags, selections, and hover states.
func (m *Model) motion_(mo tea.Mouse, sx, sy int) tea.Cmd {
	if m.resizer != nil {
		if mo.Button != tea.MouseLeft {
			m.resizer = nil
			return nil
		}
		m.applyResize(sx, sy)
		return m.wake()
	}
	released := false
	if m.grab != nil {
		if mo.Button == tea.MouseLeft {
			return m.drag(sx, sy)
		}
		m.letGo()
		released = true
	}
	// Forward pointer motion to a Grabber card until the left mouse button is released.
	if h := m.held; h != nil {
		if mo.Button == tea.MouseLeft {
			return tea.Batch(m.forward(h, tea.MouseMotionMsg(mo)), m.wake())
		}
		m.held = nil
		return tea.Batch(m.forward(h, tea.MouseReleaseMsg(mo)), m.wake())
	}
	if m.sel != nil && mo.Button == tea.MouseLeft {
		moved := m.extendSelection(sx, sy)
		cmd := m.sweepRepeat()
		if moved {
			return tea.Batch(cmd, m.wake())
		}
		return cmd
	}
	hot := barSpot{}
	if mo.Y < barHeight {
		hot = m.barAt(mo.X)
	}
	var hit *entry
	reg := rNone
	if ws := m.Active(); ws != nil && mo.Y >= barHeight {
		if hit = ws.at(sx, sy); hit != nil {
			reg = m.regionIn(hit, sx, sy)
		}
	}
	grip := false
	if hit != nil && !hit.closing {
		switch reg {
		case rTitle:
			grip = true
		case rLeft, rRight:
			grip = m.resizerFor(m.Active(), hit, reg) != nil
		case rBottom:
			grip = m.hintAt(hit, sx) != "" || m.resizerFor(m.Active(), hit, reg) != nil
		case rClose:
			grip = closable(hit.card)
		}
	}
	hintHot := ""
	if hit != nil && reg == rBottom {
		hintHot = m.hintAt(hit, sx)
	}
	slid := grip && (reg == rLeft || reg == rRight || reg == rBottom) && (sx != m.hoverX || sy != m.hoverY)
	m.hoverX, m.hoverY = sx, sy
	var tracked tea.Cmd
	forwarded := false
	if hit != nil && reg == rContent && !hit.closing && tracks(hit.card) && !m.onSheet(hit, sx, sy) {
		tracked, forwarded = m.forward(hit, tea.MouseMotionMsg(mo)), true
	}
	// Update Hoverer state for the content under the pointer and clear any previous target.
	pointed, px, py := m.pointedAt(hit, sx, sy)
	lit := m.pointAt(pointed, px, py)
	// Treat rContent and rPad identically for border hover state.
	inside := func(r region) bool { return r == rContent || r == rPad }
	if hit == m.hover && (reg == m.hoverEdge || inside(reg) && inside(m.hoverEdge)) && hot == m.hot && grip == m.hoverGrip &&
		hintHot == m.hintHot && !slid {
		// Skip redraw when pointer region and hover indicators are unchanged.
		m.hoverEdge = reg
		if released || lit {
			return tea.Batch(tracked, m.wake())
		}
		m.unmoved = !forwarded
		return tracked
	}
	m.hover, m.hoverEdge, m.hot, m.hoverGrip, m.hintHot = hit, reg, hot, grip, hintHot
	return tea.Batch(tracked, m.wake())
}

// press handles mouse button presses on the top bar or active workspace.
func (m *Model) press(msg tea.MouseClickMsg, sx, sy int) tea.Cmd {
	mo := tea.Mouse(msg)
	missed := m.letGo()
	m.sel = nil
	if mo.Y < barHeight {
		if mo.Button != tea.MouseLeft {
			return missed
		}
		return tea.Batch(missed, m.pressBar(m.barAt(mo.X)))
	}
	ws := m.Active()
	if ws == nil {
		return missed
	}
	e := ws.at(sx, sy)
	if e == nil {
		return missed
	}
	return tea.Batch(missed, m.pressOn(ws, e, msg, sx, sy))
}

// pressOn handles clicks on frame buttons, title actions, close buttons, title drags, edge resizes, and content.
func (m *Model) pressOn(ws *Workspace, e *entry, msg tea.MouseClickMsg, sx, sy int) tea.Cmd {
	mo := tea.Mouse(msg)
	f := e.frame()
	reg := m.regionIn(e, sx, sy)
	if reg == rBottom && mo.Button == tea.MouseLeft {
		if id := m.hintAt(e, sx); id != "" {
			return tea.Batch(m.focusEntry(e), m.fireAt(e, id))
		}
	}
	if reg == rTitle && mo.Button == tea.MouseLeft && e.lineAction != "" && sx >= e.lineX0 && sx < e.lineX1 {
		return tea.Batch(m.focusEntry(e), m.fireAt(e, e.lineAction))
	}
	// Close only on left click (middle click pastes on X11/Wayland).
	if reg == rClose && mo.Button == tea.MouseLeft {
		if !closable(e.card) {
			return m.nudge()
		}
		return m.closeEntry(e)
	}
	if reg == rContent {
		if cmd, on := m.sheetPress(e, msg, sx, sy); on {
			return cmd
		}
	}
	var cmds []tea.Cmd
	if reg == rContent {
		cmds = append(cmds, m.forward(e, msg))
	}
	if mo.Button != tea.MouseLeft {
		return tea.Batch(append(cmds, m.focusEntry(e))...)
	}
	now := m.now()
	double := e.id == m.clickID && now.Sub(m.lastClick) < doubleClick
	m.lastClick, m.clickID = now, e.id
	if double && reg == rTitle {
		m.lastClick = m.lastClick.Add(-doubleClick)
		return tea.Batch(append(cmds, m.setZoom(e, ws.zoom != e))...)
	}
	switch reg {
	case rTitle:
		m.grab = &grab{e: e, dx: sx - f.X, dy: sy - f.Y, x: sx, y: sy}
	case rLeft, rRight, rBottom:
		m.resizer = m.resizerFor(ws, e, reg)
	case rContent:
		if c := m.contentRect(f); m.grabsAt(e, sx-c.X, sy-c.Y) {
			m.held = e
		} else {
			m.beginSelection(e, sx, sy)
			if m.sel != nil {
				m.sel.mod = mo.Mod
			}
		}
	case rPad:
		// Allow selection drags starting in the padding inset to snap to the nearest content cell.
		if m.shows(e, f) {
			m.beginSelection(e, sx, sy)
			if m.sel != nil {
				m.sel.mod = mo.Mod
			}
		}
	}
	return tea.Batch(append(cmds, m.focusEntry(e))...)
}

// pressBar executes the action for a clicked bar item.
func (m *Model) pressBar(at barSpot) tea.Cmd {
	switch at.kind {
	case barBell:
		return m.ToggleTray()
	case barField:
		if a := m.notice.Action; m.notice.Text != "" && a != "" {
			return m.Fire(a)
		}
		return m.OpenPalette()
	case barDial:
		if a := m.dials[at.i].seg.Action; a != "" {
			return m.Fire(a)
		}
	case barNew:
		return m.NewWorkspace()
	case barClose:
		return m.CloseWorkspace()
	case barChip:
		return m.Switch(at.i)
	case barSession, barChild:
		if m.sessionOpen != nil && at.i < len(m.sessions) {
			return m.sessionOpen(m.sessions[at.i].key)
		}
	case barMore:
		if m.sessionMore != "" {
			return m.Fire(m.sessionMore)
		}
	}
	return nil
}

// resizerFor returns a resizer for dragging the given frame edge, or nil if that edge is immovable.
func (m *Model) resizerFor(ws *Workspace, e *entry, reg region) *resizer {
	if e.floating {
		return &resizer{e: e, edge: reg}
	}
	if len(ws.tiles) < 2 || ws.zoom != nil {
		return nil
	}
	if ws.mode == Dwindle {
		if s := ws.splitFor(e, reg); s != nil {
			return &resizer{e: e, edge: reg, split: s}
		}
		return nil
	}
	// Master/stack divider is vertical when side-by-side and horizontal when stacked; intra-column borders resize sibling weights.
	live := ws.live()
	main := min(ws.MainCount(), len(live))
	at := slices.Index(live, e)
	inMain := func(o *entry) bool { i := slices.Index(live, o); return i >= 0 && i < main }
	split := at >= 0 && main < len(live)
	wide := split && live[0].box.W < m.stage().W
	switch {
	case split && wide && inMain(e) && reg == rRight:
		return &resizer{e: e, edge: reg}
	case split && wide && !inMain(e) && reg == rLeft && inMain(ws.neighbor(e, Left)):
		return &resizer{e: e, edge: reg}
	case split && !wide && at == main-1 && reg == rBottom:
		return &resizer{e: e, edge: reg}
	case at >= 0 && reg == rBottom:
		if below := ws.neighbor(e, Down); below != nil && inMain(below) == inMain(e) {
			return &resizer{e: e, edge: reg, other: below}
		}
	}
	return nil
}

// applyResize updates split ratios, weights, or floating bounds to track the dragged edge within minimum size constraints.
func (m *Model) applyResize(sx, sy int) {
	r := m.resizer
	ws := r.e.ws
	st := m.stage()
	gr := m.grid()
	switch {
	case r.e.floating:
		b := r.e.fbox
		switch r.edge {
		case rLeft:
			right := b.X + b.W
			b.X = min(max(sx, st.X), right-gr.minW)
			b.W = right - b.X
		case rRight:
			b.W = max(sx-b.X+1, gr.minW)
		case rBottom:
			b.H = max(sy-b.Y+1, gr.minH)
		}
		r.e.fbox = clampIn(b, st)
	// Align the split boundary with the pointer while preserving the inter-tile gap.
	case r.split != nil:
		box := r.split.box
		lo, hi := r.split.splitRange(gr)
		if r.split.vertical {
			aw := sx - box.X + 1
			if r.edge == rLeft {
				aw = sx - box.X - gr.x
			}
			r.split.ratio = min(max(float64(aw)/float64(max(box.W, 1)), lo), hi)
		} else {
			r.split.ratio = min(max(float64(sy-box.Y+1)/float64(max(box.H, 1)), lo), hi)
		}
	case r.other != nil:
		a, b := r.e, r.other
		top, bottom := a.box.Y, b.box.Y+b.box.H
		// Preserve weights if combined height cannot accommodate two minimum frames.
		if bottom-top-gr.y < 2*gr.minH {
			break
		}
		ha := min(max(sy-top+1, gr.minH), bottom-top-gr.y-gr.minH)
		hb := bottom - top - gr.y - ha
		total := a.weight + b.weight
		a.weight = total * float64(ha) / float64(ha+hb)
		b.weight = total - a.weight
	case r.edge == rBottom:
		lo, hi := masterRange(st.W, st.H, gr)
		ws.ratio = min(max(float64(sy-st.Y+1)/float64(max(st.H, 1)), lo), hi)
	default:
		mw := sx - st.X + 1
		if r.edge == rLeft {
			mw = sx - st.X - gr.x
		}
		lo, hi := masterRange(st.W, st.H, gr)
		ws.ratio = min(max(float64(mw)/float64(max(st.W, 1)), lo), hi)
	}
	m.retarget(ws)
	for _, e := range ws.entries() {
		if !e.closing {
			e.rect.Snap()
		}
	}
}

// drag moves a grabbed floating card or swaps a tiled card as it crosses other tile slots.
func (m *Model) drag(sx, sy int) tea.Cmd {
	g := m.grab
	if !g.moved {
		if sx == g.x && sy == g.y {
			return nil
		}
		g.moved, g.e.held = true, true
	}
	ws := g.e.ws
	g.e.rect.X.Pos, g.e.rect.X.Vel = float64(sx-g.dx), 0
	g.e.rect.Y.Pos, g.e.rect.Y.Vel = float64(sy-g.dy), 0
	if g.e.floating {
		g.e.fbox.X, g.e.fbox.Y = sx-g.dx, sy-g.dy
		g.e.fbox = clampIn(g.e.fbox, m.stage())
		g.e.box = g.e.fbox
		g.e.rect.Set(float64(g.e.box.X), float64(g.e.box.Y), float64(g.e.box.W), float64(g.e.box.H))
		return m.wake()
	}
	if ws.zoom != nil {
		return m.wake()
	}
	if slot := ws.slotAt(sx, sy); slot >= 0 && ws.tiles[slot] != g.e && !ws.tiles[slot].closing {
		ws.swap(g.e, ws.tiles[slot])
		m.retarget(ws)
	}
	return m.wake()
}

// release completes active resizes, grabs, selections, and window drags.
func (m *Model) release(msg tea.MouseReleaseMsg, sx, sy int) tea.Cmd {
	if m.resizer != nil {
		m.resizer = nil
		m.reshape()
		return m.wake()
	}
	if h := m.held; h != nil {
		m.held = nil
		cmd := m.forward(h, msg)
		// Transfer hover state from the released Grabber card to whatever is now under the pointer.
		var e *entry
		if ws := m.Active(); ws != nil {
			e = ws.at(sx, sy)
		}
		pointed, px, py := m.pointedAt(e, sx, sy)
		m.pointed = h
		m.pointAt(pointed, px, py)
		return tea.Batch(cmd, m.wake())
	}
	if s := m.sel; s != nil {
		still := !s.moved
		cmd := m.endSelection()
		if ws := m.Active(); ws != nil {
			if e := ws.at(sx, sy); e != nil && m.regionIn(e, sx, sy) == rContent {
				cmds := []tea.Cmd{cmd, m.forward(e, msg)}
				if c := m.contentRect(e.frame()); still && e == s.e && sx-c.X == s.x0 && sy-c.Y == s.y0 {
					cmds = append(cmds, m.send(e, TapMsg{X: s.x0, Y: s.y0 + e.over.shift(), Mod: s.mod | msg.Mod, Link: e.linkAt(s.x0, s.y0)}))
				}
				return tea.Batch(cmds...)
			}
		}
		return cmd
	}
	if g := m.grab; g != nil {
		moved := g.moved
		m.letGo()
		if moved {
			m.hover = nil
			m.retarget(g.e.ws)
			return m.wake()
		}
	}
	if ws := m.Active(); ws != nil {
		if e := ws.at(sx, sy); e != nil && m.regionIn(e, sx, sy) == rContent && !m.onSheet(e, sx, sy) {
			return m.forward(e, msg)
		}
	}
	return nil
}

// Sticky prevents an overlay from being discarded when another overlay opens above it.
type Sticky interface {
	Sticky() bool
}

// sticky reports whether e wraps a Sticky overlay.
func sticky(e *entry) bool {
	s, ok := e.card.(Sticky)
	return ok && s.Sticky()
}

// ShowOverlay displays c as the active modal overlay, pushing any Sticky overlay onto the covered stack.
func (m *Model) ShowOverlay(c Card) tea.Cmd {
	if c == nil {
		return nil
	}
	cmds := []tea.Cmd{m.closeTray()}
	if m.overlay != nil && m.overlay.card == c {
		m.covered = slices.DeleteFunc(m.covered, func(h *entry) bool { return h.card == c })
		m.placeOverlay()
		return tea.Batch(append(cmds, m.send(m.overlay, FocusMsg{Focused: true}), m.wake())...)
	}
	var existing *entry
	if i := slices.IndexFunc(m.covered, func(h *entry) bool { return h.card == c }); i >= 0 {
		existing = m.covered[i]
		m.covered = slices.Delete(m.covered, i, i+1)
	}
	if m.overlay != nil {
		if sticky(m.overlay) {
			cmds = append(cmds, m.send(m.overlay, FocusMsg{}))
			m.covered = append(m.covered, m.overlay)
		} else {
			cmds = append(cmds, m.send(m.overlay, FocusMsg{}), m.send(m.overlay, ClosedMsg{}))
			m.part(m.overlay)
		}
	} else if focused := m.focused(); focused != nil {
		cmds = append(cmds, m.send(focused, FocusMsg{}))
	}
	cmds = append(cmds, m.letGo())
	m.pointAt(nil, 0, 0)
	// Opening an overlay cancels leader mode, active drags, and selections.
	m.sel, m.leader.on = nil, false
	e := existing
	if e != nil {
		e.closing = false
		e.open.Set(1)
		e.dirty = true
	} else {
		e = m.newEntry(c, nil)
	}
	e.shownAt = m.now()
	m.overlay = e
	m.veil.Set(1)
	if m.motion == 0 {
		m.veil.Snap()
	}
	m.placeOverlay()
	if existing == nil {
		cmds = append(cmds, c.Init())
	}
	cmds = append(cmds, m.send(e, FocusMsg{Focused: true}), m.wake())
	return tea.Batch(cmds...)
}

// Dismiss closes the active overlay and restores focus to the top sticky overlay or stage window.
func (m *Model) Dismiss() tea.Cmd {
	if m.overlay == nil {
		return nil
	}
	e := m.overlay
	m.overlay = nil
	m.unpoint(e)
	m.part(e)
	cmds := []tea.Cmd{m.send(e, FocusMsg{}), m.send(e, ClosedMsg{}), m.wake()}
	for n := len(m.covered); n > 0; n = len(m.covered) {
		back := m.covered[n-1]
		m.covered = m.covered[:n-1]
		// Discard covered overlays that ceased to be sticky while hidden.
		if !sticky(back) {
			cmds = append(cmds, m.send(back, FocusMsg{}), m.send(back, ClosedMsg{}))
			continue
		}
		m.overlay = back
		m.placeOverlay()
		return tea.Batch(append(cmds, m.send(back, FocusMsg{Focused: true}))...)
	}
	m.veil.Set(0)
	if m.motion == 0 {
		m.veil.Snap()
	}
	if focused := m.focused(); focused != nil {
		cmds = append(cmds, m.send(focused, FocusMsg{Focused: true}))
	}
	return tea.Batch(cmds...)
}

// DismissCard closes c whether it is the active overlay, a covered overlay, or an attached sheet.
func (m *Model) DismissCard(c Card) tea.Cmd {
	if m.overlay != nil && m.overlay.card == c {
		return m.Dismiss()
	}
	if m.Attached(c) {
		return m.Detach(c)
	}
	for i, h := range m.covered {
		if h.card == c {
			m.covered = slices.Delete(m.covered, i, i+1)
			return tea.Batch(m.send(h, FocusMsg{}), m.send(h, ClosedMsg{}))
		}
	}
	return nil
}

// ShowsOverlay reports whether c is the active overlay or on the covered stack.
func (m *Model) ShowsOverlay(c Card) bool {
	if m.overlay != nil && m.overlay.card == c {
		return true
	}
	return slices.ContainsFunc(m.covered, func(h *entry) bool { return h.card == c })
}

// part starts the closing shrink animation for a dismissed overlay.
func (m *Model) part(e *entry) {
	if m.motion == 0 {
		m.parting = nil
		return
	}
	e.closing = true
	e.open.Set(0)
	m.aim(e)
	m.parting = e
}

// Overlay returns the active overlay card, or nil.
func (m *Model) Overlay() Card {
	if m.overlay == nil {
		return nil
	}
	return m.overlay.card
}

// placeOverlay sizes and centers the active overlay within the stage (or above the leader sheet), delegating to placeSheet for Palette.
func (m *Model) placeOverlay() {
	e := m.overlay
	if e == nil || m.width == 0 {
		return
	}
	if p, ok := e.card.(*Palette); ok {
		m.placeSheet(e, p)
		return
	}
	st := m.stage()
	// Shrink overlay bounds above the leader sheet only if a minimum frame fits above it.
	if f := m.fitLeader(); f.ok {
		if above := f.y - barHeight - st.Y; above >= m.grid().minH {
			st.H = min(st.H, above)
		}
	}
	cw, ch := minSize(e.card)
	e.fit = Box{W: max(cw, 0), H: max(ch, 0)}
	if cw <= 0 {
		cw = st.W * 7 / 10
	}
	if ch <= 0 {
		ch = st.H * 7 / 10
	}
	gr := m.grid()
	w, h := min(max(cw+2+2*m.insetX(), gr.minW), st.W), min(max(ch+2+2*space.InsetY, gr.minH), st.H)
	e.box = clampIn(Box{st.X + (st.W-w)/2, st.Y + (st.H-h)/2, w, h}, st)
	m.aim(e)
}

// placeSheet positions the Palette results frame directly below the open bar search field.
func (m *Model) placeSheet(e *entry, p *Palette) {
	fx, fw := m.openField()
	st := m.stage()
	px, py := m.insetX(), space.InsetY
	p.Measure(fw - 2*px)
	rows := min(p.Rows(), max(st.H-2-2*py, 0), sheetRows)
	if rows <= 0 {
		e.box, e.fit = Box{X: fx, Y: st.Y}, Box{}
		m.aim(e)
		return
	}
	e.fit = Box{W: fw - 2*px, H: rows}
	e.box = clampIn(Box{fx - 1, st.Y, fw + 2, rows + 2 + 2*py}, st)
	m.aim(e)
}

// hintAt returns the action ID of the bottom-border hint at column x, or "".
func (m *Model) hintAt(e *entry, x int) string {
	for _, h := range e.hints {
		if x >= h.x0 && x < h.x1 {
			return h.id
		}
	}
	return ""
}

// buttonAt prefixes synthetic action IDs for button-bar scroll arrows followed by the target button index.
const buttonAt = "wm.button."

// fireAt handles button scroll arrows, runs matching commands, or sends ActionMsg to e.
func (m *Model) fireAt(e *entry, id string) tea.Cmd {
	if at, arrow := strings.CutPrefix(id, buttonAt); arrow {
		if i, err := strconv.Atoi(at); err == nil && i < len(e.buttons) {
			e.button, e.dirty = i, true
		}
		return m.wake()
	}
	if c, ok := m.command(id); ok {
		if !c.Ready() {
			return m.nudge()
		}
		return c.Run()
	}
	return m.send(e, ActionMsg{ID: id})
}

// selection tracks an active mouse text selection inside a card's content area.
type selection struct {
	e              *entry
	x0, y0, x1, y1 int
	moved          bool
	mod            tea.KeyMod
	// px and py store the last stage pointer coordinates; tick guards pending auto-scroll ticks.
	px, py int
	tick   int
	// scroller is set when the selection started inside a SweepScroller.
	scroller SweepScroller
	// from and to bound the column of text the sweep began in. In each row it takes the runs of text that reach into that column,
	// and none of the furniture between and around them.
	from, to int
	// whole backs the one run of a row in a card that is all text, and kept the runs of the row being read.
	whole [1]Span
	kept  []Span
}

// sweepRepeatEvery is the interval between auto-scroll steps during an out-of-bounds selection drag.
const sweepRepeatEvery = 60 * time.Millisecond

// sweepTickMsg triggers one selection auto-scroll step if tick still matches.
type sweepTickMsg struct{ tick int }

// sweepRepeat schedules the next auto-scroll tick while the pointer stays outside SweepArea.
func (m *Model) sweepRepeat() tea.Cmd {
	s := m.sel
	if s == nil {
		return nil
	}
	sc := s.scroller
	if sc == nil {
		return nil
	}
	c := m.contentRect(s.e.frame())
	top, bottom := sc.SweepArea()
	if y := s.py - c.Y; y >= top && y < bottom {
		return nil
	}
	s.tick++
	tick := s.tick
	return tea.Tick(sweepRepeatEvery, func(time.Time) tea.Msg { return sweepTickMsg{tick: tick} })
}

// sweepStep advances selection auto-scroll for matching tick and schedules the next step.
func (m *Model) sweepStep(t sweepTickMsg) tea.Cmd {
	if m.sel == nil || m.sel.tick != t.tick {
		return nil
	}
	m.extendSelection(m.sel.px, m.sel.py)
	return tea.Batch(m.sweepRepeat(), m.wake())
}

// TapMsg is sent to a Selectable card on an unmoved left click at content coordinates (X, Y) with modifiers and any Link URL.
type TapMsg struct {
	X, Y int
	Mod  tea.KeyMod
	Link string
}

// span returns selection endpoints ordered top-to-bottom, left-to-right.
func (s *selection) span() (x0, y0, x1, y1 int) {
	x0, y0, x1, y1 = s.x0, s.y0, s.x1, s.y1
	if y1 < y0 || (y1 == y0 && x1 < x0) {
		x0, y0, x1, y1 = x1, y1, x0, y0
	}
	return x0, y0, x1, y1
}

// covers reports whether content cell (x, y) is within the selection range.
func (s *selection) covers(x, y int) bool {
	x0, y0, x1, y1 := s.span()
	switch {
	case y < y0 || y > y1:
		return false
	case y0 == y1:
		return x >= x0 && x <= x1
	case y == y0:
		return x >= x0
	case y == y1:
		return x <= x1
	}
	return true
}

// runs appends to into the runs of text in content row y that the sweep takes: those reaching into the column it began in.
func (s *selection) runs(y int, into []Span) []Span {
	for _, run := range s.e.textIn(y, &s.whole) {
		if run.From < s.to && run.To > s.from {
			into = append(into, run)
		}
	}
	return into
}

// settle picks the column of text the sweep keeps to: the run nearest its anchor in the anchor's row, or in the nearest row that has
// text when the anchor's row is all furniture. An anchor on furniture beside text moves onto the nearest cell of that text.
func (s *selection) settle() {
	s.from, s.to = 0, math.MaxInt
	if s.e.raw.Buffer == nil {
		return
	}
	for d, h := 0, s.e.raw.Height(); d < h; d++ {
		for _, y := range [2]int{s.y0 - d, s.y0 + d} {
			if y < 0 || y >= h {
				continue
			}
			near, gap := Span{}, -1
			for _, run := range s.e.textIn(y, &s.whole) {
				if run.From >= run.To {
					continue
				}
				if apart := max(run.From-s.x0, s.x0-(run.To-1), 0); gap < 0 || apart < gap {
					near, gap = run, apart
				}
			}
			if gap < 0 {
				continue
			}
			s.from, s.to = near.From, near.To
			if y == s.y0 {
				s.x0 = min(max(s.x0, near.From), near.To-1)
			}
			return
		}
	}
}

// text extracts selected plain text, reading off-screen rows from SweepScroller when available. A row the sweep takes no text of is
// left out rather than copied as a blank line.
func (s *selection) text() string {
	raw := s.e.raw
	if raw.Buffer == nil {
		return ""
	}
	x0, y0, x1, y1 := s.span()
	var lines []string
	if sc := s.scroller; sc != nil {
		if top, bottom := sc.SweepArea(); y0 < top || y1 >= bottom {
			for i, row := range sc.SweepRows(y0, y1) {
				from, to := row.From, row.To
				if i == 0 {
					from = max(from, x0)
				}
				if y0+i == y1 {
					to = min(to, x1+1)
				}
				if from >= to {
					continue
				}
				// Trim each row to the selected columns.
				lines = append(lines, strings.TrimRight(ansi.Cut(row.Text, from, to), " "))
			}
			return strings.Join(lines, "\n")
		}
	}
	for y := max(y0, 0); y <= y1 && y < raw.Height(); y++ {
		from, to := 0, raw.Width()-1
		if y == y0 {
			from = max(x0, 0)
		}
		if y == y1 {
			to = min(x1, raw.Width()-1)
		}
		line, took := "", false
		s.kept = s.runs(y, s.kept[:0])
		for _, run := range s.kept {
			first, last := max(run.From, from), min(run.To-1, to)
			if first > last {
				continue
			}
			var sb strings.Builder
			for x := first; x <= last; x++ {
				c := raw.CellAt(x, y)
				if c == nil || c.Width == 0 {
					continue
				}
				sb.WriteString(c.Content)
			}
			// Text on either side of furniture in a row reads on across it, one space apart.
			if took {
				line = strings.TrimRight(line, " ") + " " + strings.TrimLeft(sb.String(), " ")
			} else {
				line, took = sb.String(), true
			}
		}
		if took {
			lines = append(lines, strings.TrimRight(line, " "))
		}
	}
	return strings.Join(lines, "\n")
}

// beginSelection starts a text selection on e at stage coordinates (x, y) if e is Selectable.
func (m *Model) beginSelection(e *entry, x, y int) {
	if s, ok := e.card.(Selectable); !ok || !s.Selectable() {
		m.sel = nil
		return
	}
	c := m.contentRect(e.frame())
	m.sel = &selection{e: e, x0: min(max(x-c.X, 0), max(c.W-1, 0)), y0: min(max(y-c.Y, 0), max(c.H-1, 0)), px: x, py: y}
	m.sel.settle()
	m.sel.x1, m.sel.y1 = m.sel.x0, m.sel.y0
	if sc, ok := e.card.(SweepScroller); ok {
		if top, bottom := sc.SweepArea(); m.sel.y0 >= top && m.sel.y0 < bottom {
			m.sel.scroller = sc
		}
	}
}

// extendSelection updates the selection endpoint to stage coordinates (x, y), auto-scrolling SweepScroller if past its bounds.
func (m *Model) extendSelection(x, y int) bool {
	s := m.sel
	if s == nil {
		return false
	}
	s.px, s.py = x, y
	c := m.contentRect(s.e.frame())
	nx := min(max(x-c.X, 0), max(c.W-1, 0))
	ny := min(max(y-c.Y, 0), max(c.H-1, 0))
	scrolled := false
	if sc := s.scroller; sc != nil {
		top, bottom := sc.SweepArea()
		step := 0
		switch {
		case y-c.Y < top:
			step, ny = -1, top
		case y-c.Y >= bottom:
			step, ny = 1, max(bottom-1, top)
		}
		if step != 0 {
			// Mark dirty because SweepScroll mutates card scroll state directly.
			if moved := sc.SweepScroll(step); moved != 0 {
				s.y0 -= moved
				s.moved, s.e.dirty, scrolled = true, true, true
			}
		}
	}
	if nx == s.x1 && ny == s.y1 && s.moved && !scrolled {
		return false
	}
	if nx != s.x0 || ny != s.y0 {
		s.moved = true
	}
	s.x1, s.y1 = nx, ny
	return true
}

// endSelection finishes the selection and copies non-empty text to the clipboard.
func (m *Model) endSelection() tea.Cmd {
	s := m.sel
	if s == nil || !s.moved {
		m.sel = nil
		return nil
	}
	text := s.text()
	m.sel = nil
	if strings.TrimSpace(text) == "" {
		return nil
	}
	m.lastSel, m.lastSelAt = text, m.now()
	n := strings.Count(text, "\n") + 1
	label := lang.N(n, "Copied %d line.", "Copied %d lines.", n)
	return tea.Batch(clip.Copy(text), m.Toast(label, Success, 0))
}

// front returns the active entry (overlay or focused window) and its visible leaf card.
func (m *Model) front() (*entry, Card) {
	target := m.overlay
	if target == nil {
		target = m.focused()
	}
	if target == nil {
		return nil, nil
	}
	return target, inner(target.card)
}

// CopySelection copies the active Copier selection, returning false if none is selected.
func (m *Model) CopySelection() (tea.Cmd, bool) {
	e, c := m.front()
	copier, ok := c.(Copier)
	if !ok {
		return nil, false
	}
	cmd, copied := copier.CopySelection()
	if copied {
		e.dirty = true
	}
	return cmd, copied
}

// selectAll invokes SelectAll on the active card if it implements Selector.
func (m *Model) selectAll() tea.Cmd {
	e, c := m.front()
	if s, ok := c.(Selector); ok {
		s.SelectAll()
		e.dirty = true
	}
	return m.wake()
}

// selects reports whether the active card implements Selector.
func (m *Model) selects() bool {
	_, c := m.front()
	_, ok := c.(Selector)
	return ok
}

// Selected returns the active selection text (or last copied selection) and its timestamp.
func (m *Model) Selected() (string, time.Time) {
	if m.sel == nil || !m.sel.moved {
		return m.lastSel, m.lastSelAt
	}
	return m.sel.text(), m.now()
}
