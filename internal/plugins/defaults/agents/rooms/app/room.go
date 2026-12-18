package app

import (
	"cmp"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"github.com/charmbracelet/x/ansi"
	"google.golang.org/protobuf/proto"

	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	roomsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
	"github.com/nickheyer/icebath/v2/pkg/slashmatch"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wheel"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Composer placeholder text for active and closed rooms
const (
	messageHint = "Message the room · @handle asks one member"
	closedHint  = "This room is closed"
)

// Error message when a disbanded room's log has been purged
const logGone = "That room was disbanded and its log has expired."

// Maximum number of rows rendered in the status band between the log and composer
const bandRows = 8

// Window card for an open room, displaying the event log, active member status band, and message composer
type room struct {
	d  *desk
	id string
	// Initial room title before the first state fetch completes
	name string
	// Latest room state from the service, nil before initial load
	found *roomsv1.Room
	// Loaded log events in chronological order, highest loaded seq, and mutation counter
	events []*roomsv1.Event
	cursor int64
	ver    int
	// Total file attachments across loaded events
	filed int
	// Increments when member details or room name change so rendered logs are invalidated
	cast int
	// Increments on any visible state change for the room page overlay
	gen    int
	loaded bool
	// Latest load error and permanent gone reason
	err  error
	gone string
	// In-flight load flags for tail updates and older history pages
	reading, older bool
	// Background 1-second poll timer state and closed flag
	ticking, closed bool
	composer        *cards.Composer
	// Uploaded files staged for the next message, in-progress upload names, and pending send count
	attached  []*roomsv1.File
	attaching []string
	sending   int
	// Cached log render state, scroll offset, viewport heights, auto-follow flag, and scroll anchor
	drawn  painting
	top    int
	rows   int
	prompt int
	follow bool
	pin    anchor
	// Log scrollbar geometry, column offset (-1/0 when hidden), drag grip, and layout helper
	bar  cards.Scrollbar
	barX int
	grip render.Grip
	side render.Scrolled
	// Autocomplete popup viewport bounds and row count (0 when closed)
	popAt, popCut, popShown int
	// True while dragging a mouse text selection inside the composer
	selecting bool
	// Mouse wheel velocity tracker, nil before first scroll
	turns *wheel.Wheel
	// Cached status band layout and its scroller
	banded     bandShot
	bandScroll toolsapp.Scroller
	// Set when a member reply arrives while the window is unfocused
	unseen bool
	// Cached status bar signature to suppress redundant updates
	barred string
	// Spinner animation start time and last rendered frame index
	since time.Time
	spun  int
	// Open room detail overlay page, nil when closed
	sheet *sheet
}

// Cached rendered log lines and their layout inputs
type painting struct {
	ok          bool
	w           int
	look        theme.ID
	day         string
	ver, cast   int
	more, older bool
	lines       []string
	owners      []int64
	starts      map[int64]int
	marks       []int
	each        map[int64][]string
}

// Scroll anchor pinning the viewport to an event seq and line offset during history prepends
type anchor struct {
	seq int64
	off int
}

func newRoom(d *desk, id, name string) *room {
	kit := d.kit
	r := &room{d: d, id: id, name: name, follow: true, since: time.Now(),
		composer: cards.NewComposer(kit.Env.Theme, kit.Env.Keys, "", func() string { return kit.Env.WorkDir() })}
	r.composer.SessionID = r.Key()
	r.composer.Literal = true
	r.composer.History = kit.History
	r.composer.Hint = messageHint
	r.composer.Apply = r.take
	// Bind kit settings so draft recovery preferences apply to the composer
	r.composer.Settings = kit.Env.Settings
	return r
}

func (r *room) Title() string    { return cmp.Or(plain(r.found.GetName()), plain(r.name), "Room") }
func (r *room) Key() string      { return roomKey(r.id) }
func (r *room) Kind() string     { return "Room" }
func (r *room) Glyph() string    { return r.d.kit.Env.Theme.Glyphs.Agent }
func (r *room) Selectable() bool { return true }

// Sweeps returns the text of row y: a log row's short of the scrollbar rail, an activity row's short of its band's rail, and none in
// the prompt, which selects its own text.
func (r *room) Sweeps(y int, spans []wm.Span) []wm.Span {
	switch {
	case y < 0 || y >= r.prompt-space.Gap:
		return spans
	case y < r.rows:
		to := math.MaxInt
		if r.barX > 0 {
			to = r.barX
		}
		return append(spans, wm.Span{From: 0, To: to})
	}
	if from, to, ok := r.bandScroll.Text(y); ok {
		return append(spans, wm.Span{From: from, To: to})
	}
	return append(spans, wm.Span{From: 0, To: math.MaxInt})
}
func (r *room) MinSize() (int, int) { return 40, 10 }

func (r *room) Init() tea.Cmd {
	return tea.Batch(r.load(), r.watch(), r.d.limits())
}

// Reports whether the room is still open and accepting messages.
func (r *room) live() bool {
	return r.gone == "" && r.found.GetDisbanded() == nil
}

// Returns the reason the room is no longer accepting messages.
func (r *room) shut() string {
	if r.gone != "" {
		return r.gone
	}
	return "This room has been disbanded and no longer accepts messages."
}

// Returns the number of items waiting on user input.
func (r *room) waiting() int {
	return int(r.found.GetStatus().GetWaiting())
}

// Returns the status bar urgency signal for this room window.
func (r *room) signal() wm.Signal {
	status := r.found.GetStatus()
	switch {
	case !r.live():
		return wm.Idle
	case status.GetWaiting() > 0:
		return wm.Blocked
	case status.GetStalled():
		return wm.Failed
	case r.unseen:
		return wm.Fresh
	case status.GetWorking():
		return wm.Working
	}
	return wm.Idle
}

// Describes the first pending approval or stalled reply for status notices.
func (r *room) asking() string {
	status := r.found.GetStatus()
	if asks := status.GetApprovals(); len(asks) > 0 {
		return asked(r.who(asks[0].GetMember()), asks[0])
	}
	if pending := status.GetPending(); len(pending) > 0 {
		return waited(r.who(pending[0].GetMember()), pending[0], status.GetError())
	}
	return strs.Count(r.waiting(), "item") + " waiting"
}

// Reports whether a paused discussion can be resumed under the continuation limit.
func (r *room) resumable() bool {
	pause := r.found.GetStatus().GetPause()
	return r.live() && pause.GetPaused() && pause.GetGrants() < pause.GetMost()
}

// Fetches updated room state and new log events after r.cursor (or the latest page on first load).
func (r *room) load() tea.Cmd {
	if r.reading || r.closed || r.gone != "" {
		return nil
	}
	r.reading = true
	ctx, id, after, first := r.d.kit.Env.Ctx, r.id, r.cursor, len(r.events) == 0
	return tui.AsyncTo(r, func() func() tea.Cmd {
		state, err := r.d.service.State(ctx, &roomsv1.StateRequest{Room: id, Disbanded: true})
		var fresh []*roomsv1.Event
		if err == nil {
			request := &roomsv1.LogRequest{Room: id, After: after, Disbanded: true}
			if first {
				request.Newest, request.Limit = true, logPage
			}
			for {
				page, failed := r.d.service.Log(ctx, request)
				if failed != nil {
					err = failed
					break
				}
				fresh = append(fresh, page.GetEvents()...)
				if !page.GetMore() || len(page.GetEvents()) == 0 || page.GetCursor() <= request.GetAfter() {
					break
				}
				request = &roomsv1.LogRequest{Room: id, After: page.GetCursor(), Disbanded: true}
			}
		}
		return func() tea.Cmd {
			r.reading = false
			return r.took(state.GetRoom(), fresh, err)
		}
	})
}

// Applies a room fetch result, updating room metadata, appended events, unread indicators, and status urgency.
func (r *room) took(found *roomsv1.Room, fresh []*roomsv1.Event, err error) tea.Cmd {
	was, first, failed := r.found, !r.loaded, r.err
	changed := first || (err == nil) != (r.err == nil)
	r.loaded, r.err = true, err
	if found != nil && !proto.Equal(found, was) {
		if !slices.EqualFunc(found.GetMembers(), was.GetMembers(), func(a, b *roomsv1.Member) bool { return proto.Equal(a, b) }) ||
			found.GetName() != was.GetName() {
			r.cast++
		}
		r.found, changed = found, true
	}
	if err != nil && found == nil && connect.CodeOf(err) == connect.CodeNotFound {
		r.gone, r.err = plain(lang.Reason(err)), nil
		if was.GetDisbanded() != nil {
			r.gone = logGone
		}
	}
	if !r.live() {
		r.composer.Hint = closedHint
	}
	added := r.keep(fresh)
	changed = changed || len(added) > 0
	focused := r.d.kit.Focused() == wm.Card(r)
	var cmds []tea.Cmd
	// Raise a failure toast on the room page only on the first error after a successful read
	if r.sheet != nil && r.err != nil && failed == nil {
		cmds = append(cmds, r.sheet.hub.Fail(lang.Reason(r.err)))
	}
	if !first && !focused && slices.ContainsFunc(added, func(e *roomsv1.Event) bool { return e.GetKind() == kindReply }) {
		r.unseen = true
	}
	// Trigger window attention urgency when an unfocused room becomes stalled or blocked on user input
	status := r.found.GetStatus()
	urgency := r.d.kit.WM.UrgencyOf(r)
	switch {
	case first || focused:
	case status.GetStalled() && urgency != wm.Alarm:
		cmds = append(cmds, r.d.kit.WM.Attention(r, wm.Alarm))
	case status.GetWaiting() > 0 && !status.GetStalled() && urgency == wm.Calm:
		cmds = append(cmds, r.d.kit.WM.Attention(r, wm.Pulse))
	}
	if changed {
		r.gen++
		if r.sheet != nil {
			r.sheet.show()
		}
	}
	r.restate()
	return tea.Batch(cmds...)
}

// Notifies the status bar when the room's summary state changes.
func (r *room) restate() {
	now := strconv.Itoa(int(r.signal())) + " " + strconv.Itoa(r.waiting()) + " " + strconv.FormatBool(r.d.kit.Focused() == wm.Card(r)) + " " +
		r.Title() + " " + r.asking()
	if now != r.barred {
		r.barred = now
		r.d.kit.Restatus()
	}
}

// Appends new events beyond r.cursor and returns the added slice.
func (r *room) keep(fresh []*roomsv1.Event) []*roomsv1.Event {
	var added []*roomsv1.Event
	for _, e := range fresh {
		if e.GetSeq() > r.cursor {
			added = append(added, e)
			r.cursor = e.GetSeq()
			r.filed += len(carried(e))
		}
	}
	if len(added) > 0 {
		r.events = append(r.events, added...)
		r.ver++
	}
	return added
}

// Loads one page of events older than the earliest loaded event while preserving the scroll position.
func (r *room) earlier() tea.Cmd {
	if r.older || r.closed || len(r.events) == 0 || r.events[0].GetSeq() <= 1 {
		return nil
	}
	r.older = true
	ctx, id, oldest := r.d.kit.Env.Ctx, r.id, r.events[0].GetSeq()
	return tui.AsyncTo(r, func() func() tea.Cmd {
		var got []*roomsv1.Event
		var err error
		for after := max(oldest-1-logPage, 0); after < oldest-1; {
			page, failed := r.d.service.Log(ctx, &roomsv1.LogRequest{Room: id, After: after, Limit: int32(min(logPage, oldest-1-after)),
				Disbanded: true})
			if failed != nil {
				err = failed
				break
			}
			if len(page.GetEvents()) == 0 || page.GetCursor() <= after {
				break
			}
			got = append(got, page.GetEvents()...)
			after = page.GetCursor()
		}
		return func() tea.Cmd {
			r.older = false
			return r.prepend(got, err)
		}
	})
}

// Prepends contiguous earlier events before the current log head while keeping the viewport anchored.
func (r *room) prepend(got []*roomsv1.Event, err error) tea.Cmd {
	if len(r.events) == 0 {
		return nil
	}
	oldest := r.events[0].GetSeq()
	var before []*roomsv1.Event
	for _, e := range got {
		if e.GetSeq() < oldest {
			before = append(before, e)
		}
	}
	if len(before) > 0 && before[len(before)-1].GetSeq() == oldest-1 {
		r.hold()
		for _, e := range before {
			r.filed += len(carried(e))
		}
		r.events = append(before, r.events...)
		r.ver++
		r.gen++
		if r.sheet != nil {
			r.sheet.show()
		}
	}
	if err != nil {
		return wm.Notify("Could not load earlier messages in "+r.Title()+". "+strs.Full(lang.Reason(err)), wm.Error)
	}
	return nil
}

// Captures the topmost visible event and line offset as a scroll anchor when auto-follow is off.
func (r *room) hold() {
	owners := r.drawn.owners
	if r.follow || len(owners) == 0 {
		return
	}
	top := min(max(r.top, 0), len(owners)-1)
	seq := owners[top]
	if seq == 0 {
		at := slices.IndexFunc(owners, func(owner int64) bool { return owner != 0 })
		if at < 0 {
			return
		}
		seq = owners[at]
	}
	r.pin = anchor{seq: seq, off: top - r.drawn.starts[seq]}
}

// Starts the 1-second background poll loop while the window is open in the active workspace.
func (r *room) watch() tea.Cmd {
	if r.ticking {
		return nil
	}
	r.ticking = true
	return r.tick()
}

func (r *room) tick() tea.Cmd {
	return tui.After(r.d.kit.Env.Ctx, roomEvery, func() tea.Cmd {
		if r.closed {
			r.ticking = false
			return nil
		}
		if space := r.d.kit.WM.WorkspaceOf(r); space == nil || space != r.d.kit.WM.Active() {
			return r.tick()
		}
		return tea.Batch(r.tick(), r.load())
	})
}

func (r *room) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	switch msg := msg.(type) {
	case wm.ClosedMsg:
		r.closed = true
		r.d.rooms = slices.DeleteFunc(r.d.rooms, func(open *room) bool { return open == r })
		r.d.kit.Restatus()
		return r, nil
	case wm.FocusMsg:
		if msg.Focused {
			r.unseen = false
		}
		r.restate()
		return r, r.composer.SetFocus(msg.Focused)
	case wm.ActionMsg:
		return r, r.action(msg.ID)
	case tea.KeyPressMsg, tea.PasteMsg, tea.ClipboardMsg:
		cmd := r.composer.Update(msg)
		r.complete()
		return r, cmd
	case cards.ComposerMsg:
		// Deliver async composer results such as clipboard reads
		return r, r.composer.Update(msg)
	case cards.SubmitMsg:
		if msg.Session == r.Key() {
			return r, r.submit(msg.Text)
		}
	case tea.MouseWheelMsg:
		dir := 0
		switch msg.Button {
		case tea.MouseWheelUp:
			dir = -1
		case tea.MouseWheelDown:
			dir = 1
		}
		if dir == 0 {
			return r, nil
		}
		// Compute scroll distance from wheel speed and modifier keys
		if r.turns == nil {
			r.turns = wheel.New()
		}
		step := r.turns.Step(dir, msg.Mod&(tea.ModCtrl|tea.ModShift|tea.ModAlt) != 0, time.Now())
		if step == 0 {
			return r, nil
		}
		// Route wheel events over the autocomplete popup first
		if r.onPopup(msg.Y) {
			if cmd, took := r.composer.PopupWheel(step); took {
				return r, cmd
			}
		}
		// Route wheel events over the status band or composer before scrolling the log
		if r.bandScroll.On(msg.X, msg.Y) {
			r.bandScroll.Scroll(step)
			return r, nil
		}
		if msg.Y >= r.prompt && r.composer.Wheel(msg.X, msg.Y-r.prompt, step) {
			return r, nil
		}
		return r, r.scroll(step)
	case tea.MouseClickMsg:
		switch {
		case msg.Button != tea.MouseLeft:
		case r.onPopup(msg.Y):
			// Consume clicks inside the autocomplete popup so they do not hit the log underneath
			before := r.composer.Value()
			cmd, _ := r.composer.PopupClick(msg.X, msg.Y-r.popAt+r.popCut)
			if r.composer.Value() != before {
				r.complete()
			}
			return r, cmd
		case msg.Y >= 0 && msg.Y < r.rows && r.onBar(msg.X):
			return r, r.press(msg.Y)
		case r.bandScroll.On(msg.X, msg.Y):
			r.bandScroll.Press(msg.X, msg.Y)
		case msg.Y >= r.prompt:
			if cmd, took := r.composer.Click(msg.X, msg.Y-r.prompt); took {
				// Allow clicking Send with empty text when attachments are staged
				if cmd == nil && strings.TrimSpace(r.composer.Value()) == "" && len(r.attached) > 0 {
					return r, r.send("")
				}
				return r, cmd
			}
			// Start a composer text selection on mouse press
			if r.composer.Holds(msg.X, msg.Y-r.prompt) {
				r.composer.Press(msg.X, msg.Y-r.prompt)
				r.selecting = true
			}
		}
	case tea.MouseMotionMsg:
		pressed := msg.Button != tea.MouseNone
		switch {
		case r.composer.PopupHeld():
			r.composer.PopupDrag(msg.Y-r.popAt+r.popCut, pressed)
		case r.selecting:
			r.composer.Drag(msg.X, msg.Y-r.prompt)
		case r.grip.Holding():
			if at, held := r.grip.Drag(r.bar, msg.Y, pressed); held {
				return r, r.scrollTo(at)
			}
		default:
			r.bandScroll.Drag(msg.Y, pressed)
		}
	case tea.MouseReleaseMsg:
		// Release any active scrollbar thumb drags or text selection
		r.composer.Release()
		r.grip.Release()
		r.bandScroll.Release()
		r.selecting = false
	case tui.ThemeMsg:
		r.composer.SetTheme(r.d.kit.Env.Theme)
	case keys.ChangedMsg:
		r.composer.Rebind()
	}
	return r, nil
}

// CopySelection copies the composer's selected text to the clipboard.
func (r *room) CopySelection() (tea.Cmd, bool) { return r.composer.CopySelection() }

// SelectAll selects all text in the composer.
func (r *room) SelectAll() { r.composer.SelectAll() }

// Returns the active keymap contexts in priority order.
func (r *room) Contexts() []string {
	// Stash and completion panels take precedence over room bindings
	if r.composer.Stashing() {
		return []string{keys.Stash, roomContext, keys.Session, keys.Text}
	}
	if r.composer.Completing() {
		return []string{keys.Complete, roomContext, keys.Session, keys.Text}
	}
	// In vi mode, keep the composer's mode ahead of room bindings so Esc exits insert mode first
	if ctx := r.composer.ViContext(); ctx != "" {
		return []string{ctx, roomContext, keys.Session, keys.Text}
	}
	return []string{roomContext, keys.Session, keys.Text}
}

// Reports whether this room window handles the given key action ID.
func (r *room) Answers(id string) bool {
	switch {
	case id == "session.stop", strings.HasPrefix(id, "session.scroll."), strings.HasPrefix(id, "complete."):
		return true
	case strings.HasPrefix(id, "composer."):
		return id != "composer.attachments.clear"
	}
	action, known := r.d.kit.Env.Keys.Action(id)
	return !known || action.Context != keys.Session
}

func (r *room) Cursor() *tea.Cursor {
	cursor := r.composer.Cursor()
	if cursor != nil {
		cursor.Y += r.prompt
	}
	return cursor
}

// Grabs reports whether a pointer press at (x, y) should initiate a drag rather than terminal text selection.
func (r *room) Grabs(x, y int) bool {
	if r.onPopup(y) || r.composer.Holds(x, y-r.prompt) {
		return true
	}
	if r.bandScroll.On(x, y) {
		return r.bandScroll.Grabs(x, y)
	}
	return y >= 0 && y < r.rows && r.onBar(x) && r.bar.OnTrack(y)
}

// Reports whether column x falls within the log scrollbar rail.
func (r *room) onBar(x int) bool {
	return r.barX > 0 && x >= r.barX && x < r.barX+space.Rail
}

// Hover updates hover highlights for all scrollbars and popups, returning whether a redraw is needed.
func (r *room) Hover(x, y int) bool {
	changed := r.grip.Hover(r.bar, y, y >= 0 && y < r.rows && r.onBar(x))
	popRow, boxX, boxY := -1, -1, -1
	switch {
	case x < 0:
	case r.onPopup(y):
		popRow = y - r.popAt + r.popCut
	case y >= r.prompt:
		boxX, boxY = x, y-r.prompt
	}
	changed = r.composer.PopupHover(x, popRow) || changed
	changed = r.composer.Hover(boxX, boxY) || changed
	return r.bandScroll.Hover(x, y) || changed
}

// Returns footer key hints applicable to the current room state.
func (r *room) Hints() []wm.Hint {
	page := wm.Hint{Action: "rooms.room.page", Label: "room"}
	if r.waiting() > 0 {
		page.Label = "answer"
	}
	var hints []wm.Hint
	if r.live() {
		hints = append(hints, wm.Hint{Action: "composer.send", Label: "send"}, wm.Hint{Action: "rooms.room.attach"})
	}
	if len(r.attached) > 0 {
		hints = append(hints, wm.Hint{Action: "rooms.room.detach"})
	}
	hints = append(hints, page)
	if r.filed > 0 {
		hints = append(hints, wm.Hint{Action: "rooms.room.files"})
	}
	if !r.live() {
		return hints
	}
	if r.resumable() {
		hints = append(hints, wm.Hint{Action: "rooms.room.continue"})
	}
	if status := r.found.GetStatus(); status.GetWorking() || status.GetBlocked() {
		hints = append(hints, wm.Hint{Action: "rooms.room.stop"})
	}
	return hints
}

// Formats the window status bar summary.
func (r *room) Status() string {
	parts := glance(r.found)
	if r.sending > 0 {
		parts = append(parts, "sending...")
	}
	if n := len(r.attached); n > 0 {
		parts = append(parts, strs.Count(n, "file")+" attached")
	}
	if status := r.composer.Status(); status != "" {
		parts = append(parts, status)
	}
	return strings.Join(parts, " · ")
}

// Animate advances the window spinner frame if active and returns whether a redraw is needed.
func (r *room) Animate(float64) bool {
	if !r.spinning() {
		return false
	}
	frame := cards.SpinFrame(r.since)
	if frame == r.spun {
		return false
	}
	r.spun = frame
	return true
}

// Awake reports whether the window has an active spinner animation.
func (r *room) Awake() bool { return r.spinning() }

// Reports whether any loading, upload, or member task requires an animated spinner.
func (r *room) spinning() bool {
	if render.Spinner(0, r.d.kit.Env.Theme) == "" {
		return false
	}
	if (!r.loaded && r.gone == "") || len(r.attaching) > 0 {
		return true
	}
	return slices.ContainsFunc(r.found.GetStatus().GetTasks(), func(task *roomsv1.Task) bool { return task.GetStatus() == running })
}

func (r *room) action(id string) tea.Cmd {
	page := max(r.rows-2, 1)
	switch id {
	case "rooms.room.page":
		return r.page(r.landing(), nil)
	case "rooms.room.files":
		return r.page("file:", nil)
	case "rooms.room.attach":
		return r.choose(nil)
	case "rooms.room.detach":
		return r.detach()
	case "rooms.room.continue":
		return r.resume(nil)
	case "rooms.room.stop":
		if !r.live() {
			return wm.Notify(r.shut(), wm.Warn)
		}
		return r.page("", func(s *sheet) tea.Cmd { return s.stop() })
	case "session.scroll.up":
		return r.scroll(-page)
	case "session.scroll.down":
		return r.scroll(page)
	case "session.scroll.top":
		return r.scrollTo(0)
	case "session.scroll.end":
		r.follow = true
		return nil
	case "session.stop":
		if r.composer.Searching() {
			return r.composer.Action(id)
		}
		r.composer.ClearSelection()
		r.composer.BackToDraft()
		return nil
	case "complete.start":
		if r.composer.Searching() {
			return r.composer.Action(id)
		}
		r.complete()
		return nil
	case "composer.send":
		// Send staged files even when the text box is empty
		if strings.TrimSpace(r.composer.Value()) == "" && len(r.attached) > 0 && !r.composer.Searching() && !r.composer.Completing() {
			return r.alone(id)
		}
	}
	before := r.composer.Value()
	cmd := r.composer.Action(id)
	if r.composer.Value() != before {
		r.complete()
	}
	return cmd
}

// Sends staged attachments when the composer text is empty, respecting vi-mode search and insert-to-normal transitions.
func (r *room) alone(id string) tea.Cmd {
	mode := r.composer.ViContext()
	if mode == "" {
		return r.send("")
	}
	cmd := r.composer.Action(id)
	if mode == keys.ViInsert && r.composer.ViContext() == keys.ViNormal {
		return cmd
	}
	return tea.Batch(cmd, r.send(""))
}

// Populates autocomplete offers for trailing /commands or @member mentions when the cursor is at the end of input.
func (r *room) complete() {
	value := r.composer.Value()
	if r.composer.Searching() || r.composer.Offset() != utf8.RuneCountInString(value) {
		return
	}
	// Offer /attach and screen slash commands when typing a leading /command
	if typed, slashed := strings.CutPrefix(value, "/"); slashed && !strings.ContainsAny(typed, " \t\n") {
		r.composer.Offer(value, r.commands(typed), 0)
		return
	}
	start := strings.LastIndexAny(value, " \t\n") + 1
	typed, mention := strings.CutPrefix(value[start:], "@")
	if !mention {
		return
	}
	typed = strings.ToLower(typed)
	var offers []cards.Offer
	for _, member := range r.found.GetMembers() {
		if handle := plain(member.GetHandle()); strings.HasPrefix(strings.ToLower(handle), typed) {
			offers = append(offers, cards.Offer{Text: "@" + handle + " ", Display: "@" + handle, Meta: label(member)})
		}
	}
	if strings.HasPrefix("all", typed) {
		offers = append(offers, cards.Offer{Text: "@all ", Display: "@all", Meta: "every member answers"})
	}
	r.composer.Offer(value, offers, utf8.RuneCountInString(value[:start]))
}

// Builds slash command autocomplete offers (/attach and screen slash commands).
func (r *room) commands(typed string) []cards.Offer {
	items := []slashmatch.Item{{Name: "attach", About: "Attach a file to your next message"}}
	seen := map[string]bool{"attach": true}
	for _, screen := range r.d.kit.Screens() {
		if len(screen.Slash) > 0 && !seen[screen.Slash[0]] {
			seen[screen.Slash[0]] = true
			items = append(items, slashmatch.Item{Name: screen.Slash[0], Aliases: screen.Slash[1:], About: screen.Short})
		}
	}
	var offers []cards.Offer
	for _, hit := range slashmatch.Rank(items, typed) {
		name, about := hit.Name, hit.About
		if hit.Alias != "" {
			name, about = hit.Alias, strings.TrimSpace("Same as /"+hit.Name+". "+about)
		}
		offers = append(offers, cards.Offer{Text: "/" + name + " ", Display: "/" + name, Meta: about})
	}
	return offers
}

// Replaces the current completion prefix at offset replace with text.
func (r *room) take(text string, replace int) tea.Cmd {
	typed := []rune(r.composer.Value())
	return r.composer.SetValue(string(typed[:min(replace, len(typed))]) + text)
}

// Appends an @handle mention to the composer text.
func (r *room) mention(handle string) tea.Cmd {
	value := r.composer.Value()
	if value != "" && !strings.HasSuffix(value, " ") && !strings.HasSuffix(value, "\n") {
		value += " "
	}
	return r.composer.SetValue(value + "@" + handle + " ")
}

// Dispatches a submitted composer line: /attach attaches a file, registered slash commands open screens, and all other text is sent to the room.
func (r *room) submit(text string) tea.Cmd {
	r.follow = true
	if rest, ok := strings.CutPrefix(text, "/attach"); ok && (rest == "" || rest[0] == ' ' || rest[0] == '\t') {
		if path := strings.TrimSpace(rest); path != "" {
			return r.attach(path)
		}
		return r.choose(nil)
	}
	if strings.HasPrefix(text, "/") {
		if cmd, ok := r.d.kit.Slash(text); ok {
			return cmd
		}
	}
	return r.send(text)
}

// Sends text and any staged attachments to the room, restoring them to the composer on failure if the composer is still empty.
func (r *room) send(text string) tea.Cmd {
	if !r.live() {
		back, _ := r.restore(text)
		return tea.Batch(back, wm.Notify(r.shut(), wm.Warn))
	}
	files := r.attached
	r.attached = nil
	r.sending++
	r.gen++
	r.show()
	request := &roomsv1.SendRequest{Room: r.id, Text: text, Files: files, Id: "message:" + strs.Random(16)}
	ctx := r.d.kit.Env.Ctx
	return tui.AsyncTo(r, func() func() tea.Cmd {
		_, err := r.d.service.Send(ctx, request)
		return func() tea.Cmd {
			r.sending--
			if err == nil {
				return r.load()
			}
			r.attached = append(files, r.attached...)
			r.gen++
			r.show()
			said := "Your message was not sent. " + strs.Full(lang.Reason(err))
			back, put := r.restore(text)
			if put {
				said += " It has been restored to the message box."
			}
			return tea.Batch(back, wm.Notify(said, wm.Error))
		}
	})
}

// Restores unsent text into the composer if the composer is currently empty, reporting whether it was restored.
func (r *room) restore(text string) (tea.Cmd, bool) {
	if text == "" || strings.TrimSpace(r.composer.Value()) != "" {
		return nil, false
	}
	return r.composer.SetValue(text), true
}

// Refreshes the open room detail page if present.
func (r *room) show() {
	if r.sheet != nil {
		r.sheet.show()
	}
}

// Resumes a paused discussion and displays the result in hub or as a notification toast.
func (r *room) resume(hub *cards.Hub) tea.Cmd {
	pause := r.found.GetStatus().GetPause()
	switch {
	case !r.live():
		return say(hub, r.shut(), wm.Warn)
	case !pause.GetPaused():
		return say(hub, "The discussion in "+r.Title()+" is not paused.", wm.Info)
	case pause.GetGrants() >= pause.GetMost():
		return say(hub, "The discussion has already continued "+strs.Count(int(pause.GetGrants()), "time")+", reaching its limit. "+
			"Send a new message to start another.", wm.Warn)
	}
	return r.d.resume(hub, r.id, pause.GetDiscussion(), r.load)
}

// Returns the target row prefix when opening the room page ("wait:" if user input or continuation is pending).
func (r *room) landing() string {
	if r.waiting() > 0 || r.resumable() {
		return "wait:"
	}
	return ""
}

func (r *room) scroll(rows int) tea.Cmd {
	return r.scrollTo(r.top + rows)
}

// Scrolls the log viewport to top, enabling auto-follow at the bottom and loading earlier history at the top.
func (r *room) scrollTo(top int) tea.Cmd {
	last := max(len(r.drawn.lines)-r.rows, 0)
	r.top = min(max(top, 0), last)
	r.follow = r.top == last
	if r.top == 0 {
		return r.earlier()
	}
	return nil
}

// Handles a mouse press on the log scrollbar track or arrow caps.
func (r *room) press(y int) tea.Cmd {
	page := max(r.rows-2, 1)
	switch hit, at := r.grip.Press(r.bar, y); hit {
	case cards.ScrollPageUp:
		return r.scroll(-page)
	case cards.ScrollPageDown:
		return r.scroll(page)
	case cards.ScrollJump:
		return r.scrollTo(at)
	}
	return nil
}

// View lays out the log viewport, scrollbar, activity band, composer, and any completion popup for size (w, h).
func (r *room) View(w, h int) string {
	t := r.d.kit.Env.Theme
	r.composer.Fit(w)
	prompt := min(r.composer.Height(), max(h-leastRows, 1))
	// Reserve trailing columns for the scrollbar rail when wide enough
	inner := w
	if w >= cards.ScrollbarWidth {
		inner = w - space.Rail
	}
	band := r.bandLaid(w, inner, max(h-prompt-leastRows-space.Gap, 0))
	// Separate the log, activity band, and composer by space.Gap rows
	if len(band) > 0 {
		band = append(make([]string, space.Gap), band...)
	}
	r.rows = max(h-prompt-space.Gap-len(band), 1)
	r.prompt = r.rows + len(band) + space.Gap
	r.bandScroll.Place(0, r.rows+space.Gap)
	lines := r.paint(inner)
	last := max(len(lines)-r.rows, 0)
	if r.pin.seq != 0 {
		if start, drawn := r.drawn.starts[r.pin.seq]; drawn {
			r.top, r.follow = start+r.pin.off, false
		}
		r.pin = anchor{}
	}
	if r.follow {
		r.top = last
	}
	r.top = min(max(r.top, 0), last)
	body := make([]string, r.rows)
	for i := range body {
		if r.top+i < len(lines) {
			body[i] = lines[r.top+i]
		}
	}
	if len(lines) == 0 {
		copy(body, markRows("", r.empty(), inner, func(text string) string { return render.Dim(text, t) }))
	}
	r.barX = 0
	if inner < w {
		r.barX = inner
		km := r.d.kit.Env.Keys
		r.bar = r.grip.On(cards.Scrollbar{Height: r.rows, Total: len(lines), Offset: r.top, Visible: r.rows, Marks: r.drawn.marks,
			Up: km.First("session.scroll.up"), Down: km.First("session.scroll.down")})
		// Render log lines clipped before the scrollbar rail
		body = r.side.Lay(r.bar, body, w, t)
	} else {
		r.grip.Drop()
	}
	above := append(body, band...)
	r.popShown = 0
	if popup := r.composer.Popup(w, len(above)); len(popup) > 0 {
		r.popShown = min(len(popup), len(above))
		r.popCut, r.popAt = len(popup)-r.popShown, len(above)-r.popShown
		above = cards.OverlayPopup(above, popup)
	}
	above = append(above, make([]string, space.Gap)...)
	return strings.Join(append(above, r.composer.View(w, prompt)), "\n")
}

// Minimum rows reserved above the composer
const leastRows = 3

// Reports whether viewport row y lies inside the visible autocomplete popup.
func (r *room) onPopup(y int) bool {
	return r.popShown > 0 && y >= r.popAt && y < r.popAt+r.popShown
}

// Returns the placeholder text shown when the log has no visible lines.
func (r *room) empty() string {
	switch {
	case r.gone != "":
		return r.gone
	case !r.loaded:
		return "Loading room..."
	}
	return "No messages yet."
}

// Renders and caches log lines at width w, invalidating only affected inputs (width, theme, date, event version, or member changes).
func (r *room) paint(w int) []string {
	t := r.d.kit.Env.Theme
	look, day := t.ID(), time.Now().Format(time.DateOnly)
	p := &r.drawn
	more := len(r.events) > 0 && r.events[0].GetSeq() > 1
	if p.ok && p.w == w && p.look == look && p.day == day && p.ver == r.ver && p.cast == r.cast && p.more == more && p.older == r.older {
		return p.lines
	}
	if !p.ok || p.w != w || p.look != look || p.day != day || p.cast != r.cast {
		p.each = map[int64][]string{}
	}
	var lines []string
	var owners []int64
	starts := map[int64]int{}
	var marks []int
	if more {
		hint := "Scroll up to load earlier messages."
		if r.older {
			hint = "Loading earlier messages..."
		}
		for _, line := range markRows("", hint, w, func(text string) string { return render.Dim(text, t) }) {
			lines, owners = append(lines, line), append(owners, 0)
		}
	}
	// Separate user/member messages with blank lines while keeping consecutive system notes compact
	parted := false
	for _, e := range r.events {
		seq := e.GetSeq()
		said, kept := p.each[seq]
		if !kept {
			said = r.said(e, w)
			p.each[seq] = said
		}
		if len(said) == 0 {
			continue
		}
		message := e.GetKind() == kindMessage || e.GetKind() == kindReply
		if len(lines) > 0 && (message || parted) {
			for range space.Gap {
				lines, owners = append(lines, ""), append(owners, seq)
			}
		}
		parted = message
		starts[seq] = len(lines)
		if e.GetKind() == kindMessage {
			marks = append(marks, len(lines))
		}
		for range said {
			owners = append(owners, seq)
		}
		lines = append(lines, said...)
	}
	p.ok, p.w, p.look, p.day, p.ver, p.cast, p.more, p.older = true, w, look, day, r.ver, r.cast, more, r.older
	p.lines, p.owners, p.starts, p.marks = lines, owners, starts, marks
	return lines
}

// Cache key for the status band layout
type bandKey struct {
	ok             bool
	w, gen, cast   int
	look           theme.ID
	reason, gone   string
	frame          int
	loaded, closed bool
}

// Lays out the status band (activity rows plus staged attachments) capped to bandRows and available space.
func (r *room) bandLaid(w, inner, room int) []string {
	status, own := r.band(inner)
	room = min(room, bandRows)
	if room <= 0 || len(status)+len(own) == 0 {
		r.bandScroll.Hide()
		return nil
	}
	lay := func(body []string, rows int) []string {
		if inner < w {
			return r.bandScroll.Lay(body, 0, 0, w, rows, "", "", nil, r.d.kit.Env.Theme)
		}
		return r.bandScroll.Bare(body, 0, 0, w, rows)
	}
	gap := 0
	if len(status) > 0 && len(own) > 0 {
		gap = space.Gap
	}
	switch {
	case len(status)+gap+len(own) <= room || len(status) == 0:
		whole := append(append(slices.Clip(status), make([]string, gap)...), own...)
		return lay(whole, min(len(whole), room))
	case room-gap-len(own) >= 1:
		rows := lay(status, room-gap-len(own))
		return append(append(rows, make([]string, gap)...), own...)
	}
	whole := append(append(slices.Clip(status), make([]string, gap)...), own...)
	return lay(whole, room)
}

// Returns cached status and attachment lines for width w, recomputing when inputs change.
func (r *room) band(w int) (status, own []string) {
	t := r.d.kit.Env.Theme
	key := bandKey{ok: true, w: w, gen: r.gen, cast: r.cast, look: t.ID(), gone: r.gone, loaded: r.loaded, closed: !r.live()}
	if r.err != nil {
		key.reason = lang.Reason(r.err)
	}
	if r.spinning() {
		key.frame = cards.SpinFrame(r.since)
	}
	if r.banded.key != key {
		status, own := r.drawBand(w)
		r.banded = bandShot{key: key, status: status, own: own}
	}
	return r.banded.status, r.banded.own
}

// Cached band output and its cache key
type bandShot struct {
	key         bandKey
	status, own []string
}

// Renders status/pending lines and staged attachment lines for the band at width w.
func (r *room) drawBand(w int) (active, own []string) {
	t := r.d.kit.Env.Theme
	paint := func(tint func(string, theme.Theme) string) func(string) string {
		return func(text string) string { return tint(text, t) }
	}
	spinner := render.Cool(render.Spinner(cards.SpinFrame(r.since), t), t)
	var lines [][]string
	if len(r.attaching) > 0 {
		names := make([]string, len(r.attaching))
		for i, name := range r.attaching {
			names[i] = plain(name)
		}
		own = append(own, markRows(spinner, "Attaching "+strs.And(names)+"...", w, paint(render.Dim))...)
	}
	if len(r.attached) > 0 {
		names := make([]string, len(r.attached))
		for i, file := range r.attached {
			names[i] = plain(file.GetName()) + " · " + strs.Bytes(file.GetSize())
		}
		own = append(own, markRows(render.Warm(t.Glyphs.Attach, t), strings.Join(names, ", "), w, paint(render.Warm))...)
	}
	status := r.found.GetStatus()
	switch {
	case r.gone != "":
		lines = append(lines, markRows("", r.gone, w, paint(render.Bad)))
	case !r.loaded:
		lines = append(lines, markRows(spinner, "Loading room...", w, paint(render.Dim)))
	case r.err != nil && r.found == nil:
		lines = append(lines, markRows("", "Could not load room. "+strs.Full(plain(lang.Reason(r.err)))+" Retrying every second.",
			w, paint(render.Warm)))
	case r.err != nil:
		lines = append(lines, markRows("", "Could not refresh room; showing cached state. "+
			strs.Full(plain(lang.Reason(r.err))), w, paint(render.Warm)))
	}
	if r.found.GetDisbanded() != nil && r.gone == "" {
		lines = append(lines, markRows("", "This room is permanently closed. Its log remains available temporarily.", w, paint(render.Dim)))
	}
	if status.GetStalled() {
		text := "Could not dispatch member replies"
		if why := plain(status.GetError()); why != "" {
			text += ": " + why
		}
		lines = append(lines, markRows("", text, w, paint(render.Bad)))
	}
	for _, ask := range status.GetApprovals() {
		text := render.Warm(asked(r.who(ask.GetMember()), ask), t)
		if ask.GetChoice() != "" {
			text += render.Dim(" · answered", t)
		}
		lines = append(lines, markRows("", text, w, nil))
	}
	for _, wait := range status.GetPending() {
		if wait.GetStatus() == stalled {
			continue
		}
		lines = append(lines, markRows("", waited(r.who(wait.GetMember()), wait, status.GetError()), w, paint(render.Warm)))
	}
	if pause := status.GetPause(); pause.GetPaused() && r.live() {
		if left := int(pause.GetMost() - pause.GetGrants()); left > 0 {
			lines = append(lines, markRows("", render.Warm("The discussion paused.", t)+
				render.Dim(" "+strconv.Itoa(left)+" of "+strconv.Itoa(int(pause.GetMost()))+" continues left", t), w, nil))
		} else {
			lines = append(lines, markRows("", "The discussion paused and reached its continue limit. Send a new message to start another.", w,
				paint(render.Warm)))
		}
	}
	for _, task := range status.GetTasks() {
		words := doing(task.GetStatus(), r.who(task.GetMember()))
		switch task.GetStatus() {
		case running:
			lines = append(lines, markRows(spinner, words, w, paint(render.Cool)))
		case queued:
			lines = append(lines, markRows("", words, w, paint(render.Dim)))
		case stopping:
			lines = append(lines, markRows("", words, w, paint(render.Warm)))
		}
		// Deferred and unknown-outcome replies are rendered in the pending list above
	}
	for _, line := range lines {
		active = append(active, line...)
	}
	return active, own
}

// Column separator padding between a title and its details
var apart = sync.OnceValue(func() string { return strings.Repeat(" ", render.ColumnGap) })

// Wraps and indents text at space.Lead with mark in the gutter, replacing carriage returns so lines cannot overwrite the mark.
func markRows(mark, text string, w int, paint func(string) string) []string {
	head := mark + strings.Repeat(" ", max(space.Lead-ansi.StringWidth(mark), 1))
	if w-ansi.StringWidth(head) < 1 {
		head = ""
	}
	text = strings.ReplaceAll(text, "\r", " ")
	parts := strings.Split(render.Wrap(text, max(w-ansi.StringWidth(head), 1)), "\n")
	for i, part := range parts {
		if paint != nil {
			part = paint(part)
		}
		if i == 0 {
			parts[i] = head + part
		} else {
			parts[i] = strings.Repeat(" ", ansi.StringWidth(head)) + part
		}
	}
	return parts
}
