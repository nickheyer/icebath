package app

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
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

// Hint in an empty room message box, and the hint once the room takes no more messages
const (
	messageHint = "Message the room · @handle asks one member"
	closedHint  = "This room takes no more messages"
)

// Message for a log removed with its disbanded room
const logGone = "That room was disbanded and its log is gone."

// bandRows is the number of rows the band between the log and the message box shows at most, the rest scrolled into view beside the band's
// scrollbar.
const bandRows = 8

// room is a room's window: its log so far over the members' current work and the requests that wait on the user, and a message box that
// sends to the room with its attached files. It reads the room again every second while its space shows.
type room struct {
	d  *desk
	id string
	// Room name given when the window opened, used until the first read returns the real name
	name string
	// The room and its work status from the last read, nil before the first read
	found *roomsv1.Room
	// Log events read so far, oldest first, the newest seq, and a count of changes to them
	events []*roomsv1.Event
	cursor int64
	ver    int
	// Count of files attached to the messages read so far
	filed int
	// Count of member changes, so the log is drawn again with the current member names
	cast int
	// Count of changes to what the room shows, which the room page tracks
	gen    int
	loaded bool
	// Why the last read failed, nil once one went through, and why the room can no longer be read, empty while it can
	err  error
	gone string
	// Reads in progress: one for the room and its newest events, and one for earlier events
	reading, older bool
	// The chain that reads the room every second runs, and the window closed, which ends it
	ticking, closed bool
	composer        *cards.Composer
	// Files kept in the room for the next message, the names of those being read and kept, and the messages on their way
	attached  []*roomsv1.File
	attaching []string
	sending   int
	// The log from the last draw, the first visible line, the rows the lines take, the row where the message box starts, whether the view
	// follows the newest line, and the anchor the view keeps while earlier events arrive above it
	drawn  painting
	top    int
	rows   int
	prompt int
	follow bool
	pin    anchor
	// Scrollbar beside the log as last drawn, its column, 0 while the window is too narrow for one, its grip, which holds its thumb through a
	// drag and lights the part under the pointer, and the log's rows laid beside it
	bar  cards.Scrollbar
	barX int
	grip render.Grip
	side render.Scrolled
	// popAt is the window row that shows the suggestions' first visible row, popCut the number of suggestion rows cut off above it, and
	// popShown the number of suggestion rows shown, 0 while no suggestion shows.
	popAt, popCut, popShown int
	// selecting is true while the mouse button pressed on the message box's text stays down, so the drag selects text in the box.
	selecting bool
	// turns has the timing for the recent mouse wheel steps over the log, which sets the next step's distance. It is nil before the first
	// step.
	turns *wheel.Wheel
	// banded is the band under the log as last laid out, and bandScroll scrolls it beside its own scrollbar while it runs past its rows.
	banded     bandShot
	bandScroll toolsapp.Scroller
	// A reply came while the window was not focused
	unseen bool
	// Window summary last reported to the bar. The bar is asked to read the windows again only when the summary changes
	barred string
	// When the window spinners began to turn, and their frame from the last draw
	since time.Time
	spun  int
	// Room page open over the window, nil while no page is open
	sheet *sheet
}

// The log from the last draw and its inputs: the width, the theme, the day used as the base for times, the event and member change counts,
// whether earlier events exist and whether they are being read. Then its lines, the owning event for each line, the first line for each
// event, the lines that start a user message, and the drawn lines for each event at that width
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

// Log line the view keeps while earlier events arrive above it: the event that owns the line and the line offset from the first line in
// that event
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
	// The message box reads its settings from the kit, like whether a stashed draft comes back after a send
	r.composer.Settings = kit.Env.Settings
	return r
}

func (r *room) Title() string       { return cmp.Or(plain(r.found.GetName()), plain(r.name), "Room") }
func (r *room) Key() string         { return roomKey(r.id) }
func (r *room) Kind() string        { return "Room" }
func (r *room) Glyph() string       { return r.d.kit.Env.Theme.Glyphs.Agent }
func (r *room) Selectable() bool    { return true }
func (r *room) MinSize() (int, int) { return 40, 10 }

func (r *room) Init() tea.Cmd {
	return tea.Batch(r.load(), r.watch(), r.d.limits())
}

// The room takes messages: it was not disbanded and can still be read
func (r *room) live() bool {
	return r.gone == "" && r.found.GetDisbanded() == nil
}

// Why the room takes no more messages
func (r *room) shut() string {
	if r.gone != "" {
		return r.gone
	}
	return "This room was disbanded, so it takes no more messages."
}

// Count of things in the room that wait on the user: approvals, and replies or a room preparation to retry or discard
func (r *room) waiting() int {
	return int(r.found.GetStatus().GetWaiting())
}

// Window signal for the bar: the room waits on the user, it stalled, it has a reply the user has not read, or it works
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

// Describes the first thing in the room that waits on the user
func (r *room) asking() string {
	status := r.found.GetStatus()
	if asks := status.GetApprovals(); len(asks) > 0 {
		return asked(r.who(asks[0].GetMember()), asks[0])
	}
	if pending := status.GetPending(); len(pending) > 0 {
		return waited(r.who(pending[0].GetMember()), pending[0], status.GetError())
	}
	return strs.Count(r.waiting(), "thing") + " waiting"
}

// Whether the paused discussion can continue: the room is live, the discussion paused, and it was continued fewer times than the limit
// allows
func (r *room) resumable() bool {
	pause := r.found.GetStatus().GetPause()
	return r.live() && pause.GetPaused() && pause.GetGrants() < pause.GetMost()
}

// Reads the room and its log events after the last event read so far, or the newest log page on the first read, then shows the result.
// A read asked while another is running, after the window closed or once the room can no longer be read does nothing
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

// Applies a room read result: the current room, the events after those read so far, or the read error. The room page is updated to
// match. A reply that came while the window was not focused is marked unread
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
	// The room's page raises the first failure after a good read as a toast, so the reads every second do not repeat it
	if r.sheet != nil && r.err != nil && failed == nil {
		cmds = append(cmds, r.sheet.hub.Fail(lang.Reason(r.err)))
	}
	if !first && !focused && slices.ContainsFunc(added, func(e *roomsv1.Event) bool { return e.GetKind() == kindReply }) {
		r.unseen = true
	}
	// The window glows while the room is stalled or waits on the user and the window is not focused, so the bar notice action can go to it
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

// Asks the bar to read the room windows again when this window summary changes: its signal, its waiting count and first request, its name
// and whether it is focused
func (r *room) restate() {
	now := strconv.Itoa(int(r.signal())) + " " + strconv.Itoa(r.waiting()) + " " + strconv.FormatBool(r.d.kit.Focused() == wm.Card(r)) + " " +
		r.Title() + " " + r.asking()
	if now != r.barred {
		r.barred = now
		r.d.kit.Restatus()
	}
}

// Appends the new events after those read so far, oldest first, and returns the appended events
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

// Reads one page of events before the first event read so far and adds them above the log, holding the view on the line it showed. A page
// that does not reach up to that first event is dropped, so the log never shows a gap. A failed read is reported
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

// Keeps the events read before the oldest read so far above them, the view held on the line it showed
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
		return wm.Notify("Earlier messages in "+r.Title()+" could not be read. "+strs.Full(lang.Reason(err)), wm.Error)
	}
	return nil
}

// Holds the view on the line it shows, unless it follows the newest line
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

// Reads the room every second while the window is open, while its space is the one shown. Only the tick ends the chain, once the window
// closed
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
		// Results the message box read off the UI loop, like the clipboard, which it applies when they belong to it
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
		// As far as Scroll speed and how fast the wheel turns say, a row a frame with a modifier held, as a session window scrolls
		if r.turns == nil {
			r.turns = wheel.New()
		}
		step := r.turns.Step(dir, msg.Mod&(tea.ModCtrl|tea.ModShift|tea.ModAlt) != 0, time.Now())
		if step == 0 {
			return r, nil
		}
		// A turn over the suggestions moves their highlight
		if r.onPopup(msg.Y) {
			if cmd, took := r.composer.PopupWheel(step); took {
				return r, cmd
			}
		}
		// A turn over the band scrolls the band, and one over the message box scrolls its rows while it has more than it shows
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
			// A click on the suggestions picks the row under it, and never reaches the log they cover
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
				// The send button sends the files attached on their own while nothing is typed, which the box itself would not send
				if cmd == nil && strings.TrimSpace(r.composer.Value()) == "" && len(r.attached) > 0 {
					return r, r.send("")
				}
				return r, cmd
			}
			// A press on the message box's text places the cursor there and starts a selection that the drag extends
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
		// The message box releases a grabbed thumb beside its rows or beside the suggestions, and ends a selection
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

// CopySelection copies the message box's selected text, which the interrupt key does first.
func (r *room) CopySelection() (tea.Cmd, bool) { return r.composer.CopySelection() }

// SelectAll selects the whole message box.
func (r *room) SelectAll() { r.composer.SelectAll() }

// Keymap contexts for the window: the stash panel, the suggestions or the message box's vi mode while they have the keys, then the room
// keys, the message box keys and the text keys
func (r *room) Contexts() []string {
	// The stash panel keys come before the room keys while the panel is open
	if r.composer.Stashing() {
		return []string{keys.Stash, roomContext, keys.Session, keys.Text}
	}
	if r.composer.Completing() {
		return []string{keys.Complete, roomContext, keys.Session, keys.Text}
	}
	// With vi keys on, the message box's mode takes its keys ahead of the room keys, so Esc leaves insert mode before it does anything else
	if ctx := r.composer.ViContext(); ctx != "" {
		return []string{ctx, roomContext, keys.Session, keys.Text}
	}
	return []string{roomContext, keys.Session, keys.Text}
}

// Reports which session window key actions the room uses: the message box, the suggestions, the text and log scrolling, never actions
// that only an agent session has, like folding tool output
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

// Grabs reports whether a press on a cell grabs the cell rather than sweeping text, by the window's last drawing: a press on the
// suggestions, on the message box's text, which places the cursor and selects text while dragged, or on the scrollbar track beside the log
// or the band, which moves the thumb with the drag.
func (r *room) Grabs(x, y int) bool {
	if r.onPopup(y) || r.composer.Holds(x, y-r.prompt) {
		return true
	}
	if r.bandScroll.On(x, y) {
		return r.bandScroll.Grabs(x, y)
	}
	return y >= 0 && y < r.rows && r.onBar(x) && r.bar.OnTrack(y)
}

// onBar reports whether the column x lies on the log's rail in the last drawing.
func (r *room) onBar(x int) bool {
	return r.barX > 0 && x >= r.barX && x < r.barX+space.Rail
}

// Hover lights the scrollbar part under the pointer beside the log, the band, the message box or the suggestions, and reports whether a lit
// part changed, which is the only case in which the window is drawn again.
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

// Window buttons: send and attach while the room takes messages, drop files while files are attached, the room page, labelled answer
// while something waits on the user, the log files while the log has some, and Continue and Stop while they apply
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

// Window trailer: the room glance words, the messages being sent, the files attached to the next message and the message box history
// position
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

// Advances the window spinners, and redraws the window only when the spinner frame changed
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

// Keeps the frames coming while a spinner turns
func (r *room) Awake() bool { return r.spinning() }

// A spinner turns in the window: the room is read the first time, a file is being attached, or a member answers. Never in a look without
// spinner frames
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
		// Files attached with nothing typed go on their own, which the box itself would not send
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

// alone sends the attached files on their own for the send key on an empty message box. With vi keys on, the box takes the key first, so
// it goes back to insert mode as it does after any send, and a search typed on the line above the box runs in place of the send. That
// search is the one case that takes the box from a vi insert context to normal mode, and then the files stay for the next send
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

// Offers member handles for a word after @ at the end of the typed text, and @all, which every member answers. Nothing is offered while
// the cursor sits before the end, since taking an offer moves it to the end
func (r *room) complete() {
	value := r.composer.Value()
	if r.composer.Searching() || r.composer.Offset() != utf8.RuneCountInString(value) {
		return
	}
	// A line that names a command is offered what a line of the room runs, found anywhere in a name, an alias or what each does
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

// Builds the slash offers for a room line, ranked the same way the slash list ranks commands: /attach, then the screens that open by
// slash, each name once, with an alias match described as the same as its command
func (r *room) commands(typed string) []cards.Offer {
	items := []slashmatch.Item{{Name: "attach", About: "Attach a file to your next message, or pick one"}}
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

// Replaces the word being completed with the taken offer
func (r *room) take(text string, replace int) tea.Cmd {
	typed := []rune(r.composer.Value())
	return r.composer.SetValue(string(typed[:min(replace, len(typed))]) + text)
}

// Adds a member @handle to the end of the typed text
func (r *room) mention(handle string) tea.Cmd {
	value := r.composer.Value()
	if value != "" && !strings.HasSuffix(value, " ") && !strings.HasSuffix(value, "\n") {
		value += " "
	}
	return r.composer.SetValue(value + "@" + handle + " ")
}

// Handles a line sent from the message box: /attach with a path attaches the file and /attach alone asks for one, a screen slash command
// opens that screen, and anything else goes to the room as a message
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

// Sends a message to the room with the attached files, which then belong to the message. A message that failed to send goes back into the
// message box when the box is empty, with its files attached again, and a toast gives the reason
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
				said += " It is back in the message box."
			}
			return tea.Batch(back, wm.Notify(said, wm.Error))
		}
	})
}

// Puts unsent text back in the message box while the box is empty, and reports whether it did. It does nothing for empty text or when the
// box already has text
func (r *room) restore(text string) (tea.Cmd, bool) {
	if text == "" || strings.TrimSpace(r.composer.Value()) != "" {
		return nil, false
	}
	return r.composer.SetValue(text), true
}

// Refreshes the room page while it is open
func (r *room) show() {
	if r.sheet != nil {
		r.sheet.show()
	}
}

// Resumes the paused discussion and reports the outcome on the hub, or as a toast when there is no hub
func (r *room) resume(hub *cards.Hub) tea.Cmd {
	pause := r.found.GetStatus().GetPause()
	switch {
	case !r.live():
		return say(hub, r.shut(), wm.Warn)
	case !pause.GetPaused():
		return say(hub, "The discussion in "+r.Title()+" is not paused.", wm.Info)
	case pause.GetGrants() >= pause.GetMost():
		return say(hub, "The discussion went on "+strs.Count(int(pause.GetGrants()), "time")+" already, which is its limit. "+
			"A new message starts another.", wm.Warn)
	}
	return r.d.resume(hub, r.id, pause.GetDiscussion(), r.load)
}

// Key prefix for the page row where the cursor lands: the waiting items while something waits on the user or the discussion can continue,
// otherwise the first row
func (r *room) landing() string {
	if r.waiting() > 0 || r.resumable() {
		return "wait:"
	}
	return ""
}

func (r *room) scroll(rows int) tea.Cmd {
	return r.scrollTo(r.top + rows)
}

// Shows the log from the line, and follows the end when the line is the last possible top line. Scrolling to the first line reads the
// events before those read so far, when there are some
func (r *room) scrollTo(top int) tea.Cmd {
	last := max(len(r.drawn.lines)-r.rows, 0)
	r.top = min(max(top, 0), last)
	r.follow = r.top == last
	if r.top == 0 {
		return r.earlier()
	}
	return nil
}

// press pages for a press on a cap on the log's scrollbar and grabs the thumb for a press on the track. A press beside the thumb moves the
// thumb under the pointer.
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

// View lays the window out from the top: the log beside its scrollbar's rail, then the band with the room's activity, then the message box,
// each block space.Gap rows apart from the next. The band's text ends at the log's last text column, and the band scrolls beside its own
// scrollbar in the rail while it runs past its rows. The suggestions are painted over the rows above the message box, a gap above it.
func (r *room) View(w, h int) string {
	t := r.d.kit.Env.Theme
	r.composer.Fit(w)
	prompt := min(r.composer.Height(), max(h-leastRows, 1))
	// The log keeps its last columns for its scrollbar's rail where it is wide enough for one
	inner := w
	if w >= cards.ScrollbarWidth {
		inner = w - space.Rail
	}
	band := r.bandLaid(w, inner, max(h-prompt-leastRows-space.Gap, 0))
	// The lines under the log are a block apart from it, and the message box is a block apart from them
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
		// Each row ends before the rail, so no text of the log ever reaches the bar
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

// leastRows is the number of rows the message box leaves at least for the rest of a window.
const leastRows = 3

// onPopup reports whether a window row showed a suggestion row in the window's last drawing.
func (r *room) onPopup(y int) bool {
	return r.popShown > 0 && y >= r.popAt && y < r.popAt+r.popShown
}

// Message for the log area while it has no lines
func (r *room) empty() string {
	switch {
	case r.gone != "":
		return r.gone
	case !r.loaded:
		return "Reading the room..."
	}
	return "No messages yet."
}

// paint returns the lines of the log so far at the width, drawn again only when the events, the members, the width, the look or the day
// changed, and each event drawn again only when the members, the width, the look or the day changed: a message shows its arrival time for
// today and its day before that. While the log has earlier events, its first line says that they show when the view scrolls up.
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
		hint := "Earlier messages show as you scroll up."
		if r.older {
			hint = "Reading earlier messages..."
		}
		for _, line := range markRows("", hint, w, func(text string) string { return render.Dim(text, t) }) {
			lines, owners = append(lines, line), append(owners, 0)
		}
	}
	// A message is a block apart from the events before and after it, and consecutive room notes follow each other directly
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

// bandKey is the band's layout input: the width, the look, the room's and members' change counts, the reason the room can't be read and the
// spinners' frame.
type bandKey struct {
	ok             bool
	w, gen, cast   int
	look           theme.ID
	reason, gone   string
	frame          int
	loaded, closed bool
}

// bandLaid returns the band's rows in a window w columns wide, with text up to column inner, in at most room rows and at most bandRows rows:
// the room's activity, then a gap and the files attached to the next message. When the band does not fit, the activity scrolls beside the
// band's scrollbar in the rail and the files stay visible under it. When the files take every row, the full band scrolls.
// It returns nil while the band is empty or has no room.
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

// band returns the band's lines under the log as laid out w columns wide, what the room is doing and the files attached to the next
// message, laid out again only once what they show changed.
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

// bandShot is the band's last layout and its key.
type bandShot struct {
	key         bandKey
	status, own []string
}

// drawBand lays out the lines between the log and the message box: the reason the room can't be read, what waits on the user, the paused
// discussion and what the members are doing, then the files attached to the next message. Each line has its words at space.Lead, wrapped
// whole, with a spinner or a mark in the mark column.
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
		lines = append(lines, markRows(spinner, "Reading the room...", w, paint(render.Dim)))
	case r.err != nil && r.found == nil:
		lines = append(lines, markRows("", "The room could not be read. "+strs.Full(plain(lang.Reason(r.err)))+" It is read again every second.",
			w, paint(render.Warm)))
	case r.err != nil:
		lines = append(lines, markRows("", "The room could not be read again, so it shows what it had before. "+
			strs.Full(plain(lang.Reason(r.err))), w, paint(render.Warm)))
	}
	if r.found.GetDisbanded() != nil && r.gone == "" {
		lines = append(lines, markRows("", "This room is permanently closed. Its log remains available temporarily.", w, paint(render.Dim)))
	}
	if status.GetStalled() {
		text := "The members could not be given their replies"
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
			lines = append(lines, markRows("", "The discussion paused and has reached its continue limit. A new message starts another.", w,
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
		// A deferred reply, or a reply with an unknown outcome, is listed above with its question for the user
	}
	for _, line := range lines {
		active = append(active, line...)
	}
	return active, own
}

// apart is the run of blanks between a title and its details on one row, the gap between two cells in a row.
var apart = strings.Repeat(" ", render.ColumnGap)

// markRows lays out the text at space.Lead wrapped to the width, with the mark in the first row's mark column. Each row is painted
// separately so its style holds where it wraps, and a nil paint leaves the text unchanged. A width too narrow for the mark column and a
// column of text leaves the mark out whole and wraps the text from the first column. A carriage return in the text is a blank, because a
// terminal would take it back to the row's first column, over the mark.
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
