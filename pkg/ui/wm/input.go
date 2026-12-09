package wm

import (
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

// region is the part of a frame under the pointer. rPad is inside the border but off the drawn content: the inset around the content, or
// the inside of a frame too small to draw its content.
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

// closeW is the number of cells the close button takes in the top edge of a frame: the mark with a space either side, so it reads as a
// button and is easy to hit.
const closeW = 3

// closeX returns the close button's first column. The button is the top edge's last piece, followed by a blank cell, a line cell and the
// corner.
func closeX(f Box) int { return f.X + f.W - edgeLead - 1 - closeW }

// closeFits reports whether a top edge w wide fits the close button, a blank cell on each side of it, and the corner and a line cell at
// each end.
func closeFits(w int) bool { return w >= closeW+2+2*edgeLead }

// closeShows reports whether a top edge w wide shows the close button. On a frame with a title the title comes first: the button shows only
// where it leaves a title piece of minTitleW columns edgeGap line cells before it.
func closeShows(w int, titled bool) bool {
	if titled {
		return w >= frameTitleW+edgeGap+closeW+2
	}
	return closeFits(w)
}

// closes reports whether the entry's frame paints a close button on a top edge wide enough for it: a closable card on the stage, or a
// dialog other than the palette, which keeps its button while it shrinks away so its title does not move.
func (m *Model) closes(e *entry) bool {
	_, palette := e.card.(*Palette)
	return closable(e.card) && (e.ws != nil || (e == m.overlay || e == m.parting) && !palette)
}

// regionIn returns the part of the entry's frame under the stage point, telling the drawn content from the inset around it, so a press,
// a release or a pointer moving there reaches the card only where its content is painted. A frame that shows only its glyph chip has no
// content and no close mark, and an edge shows its close mark only where paintBody paints it.
func (m *Model) regionIn(e *entry, x, y int) region {
	f := e.frame()
	reg := regionOf(f, x, y)
	// A frame that shows only its glyph chip, a card that can't close, and an edge that keeps its room for the title paint no close mark,
	// so the top edge is all title there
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

// regionOf returns the part of the frame box under the stage point, everything inside the border counted as rContent.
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

// handleKey fires the action the keymap binds to the key in the overlay's or the focused card's contexts, and otherwise sends the key on
// as text.
func (m *Model) handleKey(msg tea.KeyPressMsg) tea.Cmd {
	target := m.overlay
	if target == nil {
		target = m.focused()
	}
	// Bare modifier presses never clear an active mouse sweep. Raw cards, such as embedded terminals and key recorders, still receive them.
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
	// The open tray takes its close key and the list keys without text, and every other key reaches the window
	if m.tray.on {
		if cmd, ok := m.trayKey(msg); ok {
			return cmd
		}
	}
	// The palette key pressed again in an empty palette closes the palette, and a raw card under it, such as an embedded terminal, also
	// receives that key.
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
	// A sheet that shows only its glyph chip shows nothing to answer, so the keys go on to its card
	switch s := m.sheetLive(target); {
	case target == m.overlay:
		if held, tick := m.overlayHeld(target); held {
			return tick
		}
	case s != nil && m.armed(s):
		target = s
	case s != nil:
		// Keys typed while the sheet appears still reach its card, and every key delays the sheet a little longer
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

// button handles the button keys on the target's bottom edge. A button's number, or the key its card gave it, presses that button ahead
// of every keymap action, so nothing else takes those keys while a button shows them. Tab and shift+tab move between the buttons, and
// left and right move too while the card does not take text. Enter presses the button they moved to. Without a move, enter presses the
// first button unless the card binds enter itself. Any other key goes back to the first button.
func (m *Model) button(target *entry, msg tea.KeyPressMsg) (tea.Cmd, bool) {
	// A card that takes every key as typed, like a key recorder, gets enter and tab too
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

// binds reports whether the key fires an action that the card binds in its own contexts and answers.
func (m *Model) binds(target *entry, msg tea.KeyPressMsg) bool { return m.bound(target, msg) != "" }

// bound returns the card action for the key: the first action bound to the key in one of the card's contexts, other than the global
// context, that the card answers. It is empty when the card's contexts leave the key to the manager, the global keys or the card's text.
func (m *Model) bound(target *entry, msg tea.KeyPressMsg) string {
	ctxs := contextsOf(target.card)
	for _, id := range m.keys.Lookup(ctxs, msg) {
		if a, ok := m.keys.Action(id); ok && a.Context != keys.Global && slices.Contains(ctxs, a.Context) && answers(target.card, id) {
			return id
		}
	}
	return ""
}

// Card standing in for an empty stage so global binds still fire
type blank struct{}

func (blank) Title() string                  { return "" }
func (blank) Init() tea.Cmd                  { return nil }
func (blank) Update(tea.Msg) (Card, tea.Cmd) { return blank{}, nil }
func (blank) View(int, int) string           { return "" }

// handleMouse routes the mouse to the notification tray and the toasts over everything, then to the overlay, the bar, or the card under
// the pointer. The notification parts under the pointer light up, and a toast under the pointer waits for it.
func (m *Model) handleMouse(msg tea.MouseMsg) tea.Cmd {
	msg = m.composedMouse(msg)
	// The leader sheet takes the wheel and its scrollbar, and any other click closes the keys after the leader with nothing done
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

// routeMouse delivers a mouse event to what lies under the pointer, the topmost first.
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

// Overlay that leaves the wheel turned outside its frame to the card under the pointer, so what it asks about can be read behind it
type WheelPasser interface {
	PassesWheel() bool
}

// overlayMouse routes mouse input to the overlay only, but for the bell, which toggles the tray under the veil too. A click outside the
// overlay, the field it types into and the bell dismisses it. The pointer moving with no button held over the overlay's content lights
// the control under it (Hoverer), and a card that lights controls instead of following every move does not get the move itself.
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

// overlayRoute routes mouse input to the overlay for overlayMouse. lights is true when the pointer moved with no button held over a card
// that lights the control under the pointer instead of following every move, and then the card does not get the move itself.
func (m *Model) overlayRoute(msg tea.MouseMsg, sx, sy int, lights bool) tea.Cmd {
	// moved is true when the pointer only moved, which changes nothing on screen unless it reaches part of the overlay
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
	// The top edge of an overlay carries its way out: the close mark, and the title that steps back from a view opened over the first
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
		// A drag the overlay's content took hold of goes on past its frame, and ends wherever the button comes up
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
	// A click as a guarded overlay appears was meant for what was under it
	if _, click := msg.(tea.MouseClickMsg); click && m.guards(m.overlay) && m.now().Sub(m.overlay.shownAt) < SheetArmDelay {
		return nil
	}
	// A press or a bare pointer reaches the card only on its drawn content, never on its border or the inset around the content. A wheel
	// turned anywhere on the frame scrolls it, and a drag or a release reaches it wherever the pointer is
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
	// A pointer moving over a palette's rows without moving its selection or scrolling it changes nothing on screen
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

// forward delivers a mouse message to the card in content coordinates: a window's or a dialog's content inside its frame, or a sheet's
// content inside the sheet's frame. A wheel turned over the border or the inset scrolls the content at its nearest cell, and a wheel over
// a frame with only its glyph chip is dropped, because that frame has no content.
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
	// A view that draws more rows than its box scrolls under the manager's scrollbar, and the card reads its own rows
	if cmd, took := m.overMouse(e, msg, mo.X, mo.Y); took {
		return cmd
	}
	if e.over.on {
		mo.Y += e.over.top
	}
	return m.send(e, relocate(msg, mo))
}

// grabsAt reports whether a press at the entry's content cell grabs a control: the thumb on the manager's scrollbar beside a view that
// draws more rows than its box, or a control that the card grabs, in the card's own rows.
func (m *Model) grabsAt(e *entry, x, y int) bool {
	if o := &e.over; o.on {
		if o.onRail(x, y) {
			return o.bar().OnTrack(y)
		}
		y += o.top
	}
	return grabs(e.card, x, y)
}

// hoverAt tells the entry where the pointer is, in its content cells, and reports whether its look changed: the manager's scrollbar beside
// a view that draws more rows than its box lights under the pointer, and the card gets the pointer in its own rows. A cell of -1, -1 means
// that the pointer left the content.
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

// contentOf returns the entry's content box on the stage, and whether its frame shows the content: a sheet's content box inside its frame
// in the card it waits in, otherwise the box inside the entry's own frame.
func (m *Model) contentOf(e *entry) (Box, bool) {
	if e.host != nil {
		sf, ok := m.sheetAt(e.host)
		return sf.inner, ok && sf.shows && showing(e.host) == e
	}
	f := e.frame()
	return m.contentRect(f), m.shows(e, f)
}

// relocate returns msg moved to the position in mo, with the same message kind.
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

// motion_ tracks the pointer for drags, resizes, text sweeps and hover.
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
	// A drag that a card took hold of follows the pointer wherever it goes, over other windows and past the screen's edges, until the
	// button comes up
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
	// The content under the pointer lights what is under the pointer, such as a scrollbar's thumb, and the content the pointer left puts
	// its light out
	pointed, px, py := m.pointedAt(hit, sx, sy)
	lit := m.pointAt(pointed, px, py)
	// The content and the inset around it draw the same under the pointer, so moving between them changes nothing on screen
	inside := func(r region) bool { return r == rContent || r == rPad }
	if hit == m.hover && (reg == m.hoverEdge || inside(reg) && inside(m.hoverEdge)) && hot == m.hot && grip == m.hoverGrip &&
		hintHot == m.hintHot && !slid {
		// The pointer stayed over the same part of the same card, the bar or the stage, and none of them draws anything new for the
		// pointer's position. The screen stays the same unless a card that follows the pointer received the motion, a content lit or put
		// out a light, or a card carried with no button held was released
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

// press focuses the pressed card, starts title drags, edge resizes and text sweeps, and closes a card on a middle click.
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

// pressOn carries out a press on the entry's frame: a button on its bottom edge, its line, its close mark, a title drag, an edge resize, a
// control that the card grabs, or a text sweep.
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
	// A left click on its close mark closes the window (never middle-click, which pastes on Linux)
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
		// A sweep can start in the inset beside the text, at the content's nearest cell
		if m.shows(e, f) {
			m.beginSelection(e, sx, sy)
			if m.sel != nil {
				m.sel.mod = mo.Mod
			}
		}
	}
	return tea.Batch(append(cmds, m.focusEntry(e))...)
}

// pressBar carries out a bar click: the field serves its waiting item or opens the commands, a dial fires its action, and the bell toggles
// the notification tray.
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

// resizerFor returns the resize that a drag on the entry's edge performs, and nil when that edge is fixed.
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
	// The main area is beside the stack when its tiles are narrower than the stage, and above it otherwise. The edges between the two
	// areas set the main area's share, and the edge between two tiles in one column sets their weights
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

// applyResize moves the dragged edge to the pointer, snapping the layout so it follows the hand. The edge stops where a window on either
// side of it would fall under its minimum size.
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
	// The edge held lands on the pointer: the right or bottom edge of the box before a cut, or the left edge of the box after it, the gap
	// between the two boxes kept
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
		// Two tiles too short together for a minimum frame each keep their weights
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

// Carries the grabbed card with the pointer, trading tiles live as it crosses their slots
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

// release ends drags, resizes and sweeps, and a carried card springs into its slot.
func (m *Model) release(msg tea.MouseReleaseMsg, sx, sy int) tea.Cmd {
	if m.resizer != nil {
		m.resizer = nil
		m.reshape()
		return m.wake()
	}
	if h := m.held; h != nil {
		m.held = nil
		cmd := m.forward(h, msg)
		// The drag's light goes out, and the content now under the pointer lights what is under it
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

// Overlay that only its answer or an explicit dismissal closes, held beneath the palette or a later overlay instead of dropped
type Sticky interface {
	Sticky() bool
}

// Whether the entry holds a sticky card
func sticky(e *entry) bool {
	s, ok := e.card.(Sticky)
	return ok && s.Sticky()
}

// Shows a card above everything with first claim on input, replacing any overlay up, a sticky one held beneath until this one closes
func (m *Model) ShowOverlay(c Card) tea.Cmd {
	if c == nil {
		return nil
	}
	var cmds []tea.Cmd
	m.covered = slices.DeleteFunc(m.covered, func(h *entry) bool { return h.card == c })
	if m.overlay != nil {
		if sticky(m.overlay) {
			m.covered = append(m.covered, m.overlay)
		} else {
			cmds = append(cmds, m.send(m.overlay, FocusMsg{}))
			m.part(m.overlay)
		}
	}
	cmds = append(cmds, m.letGo())
	m.pointAt(nil, 0, 0)
	// A dialog coming up closes the keys after the leader, which were meant for what was under it
	m.sel, m.leader.on = nil, false
	e := m.newEntry(c, nil)
	e.shownAt = m.now()
	m.overlay = e
	m.veil.Set(1)
	if m.motion == 0 {
		m.veil.Snap()
	}
	m.placeOverlay()
	cmds = append(cmds, c.Init(), m.send(e, FocusMsg{Focused: true}), m.wake())
	return tea.Batch(cmds...)
}

// Dismiss drops the overlay and gives input back to the sticky overlay it covered, otherwise to the focused card. The dropped overlay
// shrinks away, and the veil fades out when no covered overlay comes back.
func (m *Model) Dismiss() tea.Cmd {
	if m.overlay == nil {
		return nil
	}
	e := m.overlay
	m.overlay = nil
	m.unpoint(e)
	m.part(e)
	cmds := []tea.Cmd{m.send(e, FocusMsg{}), m.wake()}
	for n := len(m.covered); n > 0; n = len(m.covered) {
		back := m.covered[n-1]
		m.covered = m.covered[:n-1]
		// One that stopped being sticky while covered was answered meanwhile
		if !sticky(back) {
			cmds = append(cmds, m.send(back, FocusMsg{}))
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

// Closes the card wherever it waits, on top, held beneath another overlay or as a sheet in a card's frame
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
			return m.send(h, FocusMsg{})
		}
	}
	return nil
}

// Whether the card is the overlay on top or one held beneath it
func (m *Model) ShowsOverlay(c Card) bool {
	if m.overlay != nil && m.overlay.card == c {
		return true
	}
	return slices.ContainsFunc(m.covered, func(h *entry) bool { return h.card == c })
}

// Keeps a dropped overlay on screen while it shrinks away, no longer taking input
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

// Card shown above everything, nil when none is
func (m *Model) Overlay() Card {
	if m.overlay == nil {
		return nil
	}
	return m.overlay.card
}

// placeOverlay sizes the overlay from its card, with the border and the inset around the content like a tile and never under the minimum
// frame, and centers it in the stage, an odd leftover column going to the right and an odd leftover row going below, clamped inside the
// stage. On a stage too small for that size the overlay covers the full stage and keeps its inset. While the leader sheet shows, the
// stage rows above the sheet are the overlay's stage, so the sheet never covers the overlay's bottom edge and buttons. A palette hangs
// its sheet under the field it types into instead.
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
	// A screen without the rows for a minimum frame above the leader sheet leaves the overlay where it is, under the sheet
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

// placeSheet places the palette's matches at the top of the stage under the open field, in a frame with its sides one column outside the
// field. Its content then spans the open field's text columns, inside openPad blanks, so the search mark sits over the rows' mark column
// and the query over their titles. A prompt without rows has no frame.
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

// hintAt returns the action for the legend entry that the bottom edge paints under column x, or an empty string when no legend entry
// covers that column.
func (m *Model) hintAt(e *entry, x int) string {
	for _, h := range e.hints {
		if x >= h.x0 && x < h.x1 {
			return h.id
		}
	}
	return ""
}

// buttonAt is the ID prefix for an arrow in a button row. The rest of the ID is the number for the button that the arrow brings on screen.
const buttonAt = "wm.button."

// fireAt runs the command with the ID, or fires the action at the entry. An arrow in a button row selects the button with the number in
// its ID.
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

// selection is a text sweep inside one card's content, in content coordinates, with the modifier keys that were held at the press.
type selection struct {
	e              *entry
	x0, y0, x1, y1 int
	moved          bool
	mod            tea.KeyMod
	// px and py are the pointer's stage point at the last motion, and tick identifies the pending scroll step while the pointer rests past
	// the edge
	px, py int
	tick   int
	// Card text the sweep scrolls, set when the sweep started on it
	scroller SweepScroller
}

// sweepRepeatEvery is the pause between scroll steps while a sweep rests past the edge of the card text.
const sweepRepeatEvery = 60 * time.Millisecond

// sweepTickMsg asks for one scroll step for the sweep with the matching tick while the sweep rests past the edge.
type sweepTickMsg struct{ tick int }

// Next scroll step while the pointer rests past the edge of the text the sweep scrolls, none otherwise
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

// sweepStep scrolls the sweep one step and asks for the next step while the pointer rests past the edge. It skips a stale tick from a
// sweep that ended or from an earlier step.
func (m *Model) sweepStep(t sweepTickMsg) tea.Cmd {
	if m.sel == nil || m.sel.tick != t.tick {
		return nil
	}
	m.extendSelection(m.sel.px, m.sel.py)
	return tea.Batch(m.sweepRepeat(), m.wake())
}

// TapMsg goes to a card with sweepable text when a left press and its release land on one content cell with no sweep between them. X and
// Y are content coordinates, Mod has the modifier keys held at the press or the release, and Link is the hyperlink painted on that cell.
type TapMsg struct {
	X, Y int
	Mod  tea.KeyMod
	Link string
}

// Normalized corners with the start before the end in reading order
func (s *selection) span() (x0, y0, x1, y1 int) {
	x0, y0, x1, y1 = s.x0, s.y0, s.x1, s.y1
	if y1 < y0 || (y1 == y0 && x1 < x0) {
		x0, y0, x1, y1 = x1, y1, x0, y0
	}
	return x0, y0, x1, y1
}

// Reports whether a content cell falls inside the sweep, reading order like a terminal selection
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

// Plain text under the sweep, one line per row with trailing blanks trimmed, rows scrolled out of the window read from the card
func (s *selection) text() string {
	raw := s.e.raw
	if raw.Buffer == nil {
		return ""
	}
	x0, y0, x1, y1 := s.span()
	if sc := s.scroller; sc != nil && (y0 < 0 || y1 >= raw.Height()) {
		rows := sc.SweepRows(y0, y1)
		for i := range rows {
			from, to := 0, ansi.StringWidth(rows[i])
			if i == 0 {
				from = x0
			}
			if i == len(rows)-1 {
				to = x1 + 1
			}
			// The copy takes each row's swept columns, the way a sweep selects them
			rows[i] = strings.TrimRight(ansi.Cut(rows[i], from, to), " ")
		}
		return strings.Join(rows, "\n")
	}
	var lines []string
	for y := max(y0, 0); y <= y1 && y < raw.Height(); y++ {
		from, to := 0, raw.Width()-1
		if y == y0 {
			from = max(x0, 0)
		}
		if y == y1 {
			to = min(x1, raw.Width()-1)
		}
		var sb strings.Builder
		for x := from; x <= to; x++ {
			c := raw.CellAt(x, y)
			if c == nil || c.Width == 0 {
				continue
			}
			sb.WriteString(c.Content)
		}
		lines = append(lines, strings.TrimRight(sb.String(), " "))
	}
	return strings.Join(lines, "\n")
}

// beginSelection starts a sweep in the entry at the stage point when the card allows selection, from the content's nearest cell to a point
// in the inset around it.
func (m *Model) beginSelection(e *entry, x, y int) {
	if s, ok := e.card.(Selectable); !ok || !s.Selectable() {
		m.sel = nil
		return
	}
	c := m.contentRect(e.frame())
	m.sel = &selection{e: e, x0: min(max(x-c.X, 0), max(c.W-1, 0)), y0: min(max(y-c.Y, 0), max(c.H-1, 0)), px: x, py: y}
	m.sel.x1, m.sel.y1 = m.sel.x0, m.sel.y0
	if sc, ok := e.card.(SweepScroller); ok {
		if top, bottom := sc.SweepArea(); m.sel.y0 >= top && m.sel.y0 < bottom {
			m.sel.scroller = sc
		}
	}
}

// Extends the sweep to the stage point, clamped to the card content. Past the edge of text that scrolls under a sweep the text scrolls a
// row per step toward the pointer and the start of the sweep moves with it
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
			// The card scrolled its text without a message, so the text under the sweep is drawn again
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

// Ends the sweep, copying its text to the clipboard when it covered anything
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

// front returns the overlay or the focused window, and the card it shows now.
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

// CopySelection copies the front window's selection, and reports false when the window has no selection to copy.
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

// selectAll selects all the front window's text, when it has text to select.
func (m *Model) selectAll() tea.Cmd {
	e, c := m.front()
	if s, ok := c.(Selector); ok {
		s.SelectAll()
		e.dirty = true
	}
	return m.wake()
}

// selects reports whether the front window selects all its text on the select-all command.
func (m *Model) selects() bool {
	_, c := m.front()
	_, ok := c.(Selector)
	return ok
}

// Text currently swept with the time now, otherwise the text the last sweep copied with when it ended. Empty when nothing was swept
func (m *Model) Selected() (string, time.Time) {
	if m.sel == nil || !m.sel.moved {
		return m.lastSel, m.lastSelAt
	}
	return m.sel.text(), m.now()
}
