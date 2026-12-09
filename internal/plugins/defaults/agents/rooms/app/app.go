package app

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/app"
	roomsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/rooms/v1/roomsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// ID for the rooms screen
const Screen = "rooms"

// Keymap contexts: the rows in the room list and on a room page, and the window for an open room
const (
	roomsContext = "rooms"
	roomContext  = "rooms.room"
)

// How often the rooms are read again while their list is the view on top, and a room while its window is in the space shown
const (
	listEvery = 2 * time.Second
	roomEvery = time.Second
)

// Events asked for in one read from a room log: the newest when its window opens, and as many older ones each time the user reads back
const logPage = 100

// Reply and pending-item states, spelled the way the service sends them
const (
	queued        = "queued"
	running       = "running"
	stopping      = "stopping"
	indeterminate = "indeterminate"
	deferred      = "deferred"
	settled       = "settled"
	failed        = "failed"
	cancelled     = "cancelled"
	stalled       = "stalled"
)

// Answers to a member's approval request, spelled the way the service takes them
const (
	once = "once"
	deny = "deny"
)

var roomsKeys = []keys.Action{
	{ID: "rooms.stop", Context: roomsContext, Label: "stop", Doc: "Stop the work in the selected room", Default: []string{"s"}},
	{ID: "rooms.continue", Context: roomsContext, Label: "continue", Doc: "Continue the paused discussion", Default: []string{"c"}},
	{ID: "rooms.disbanded", Context: roomsContext, Label: "disbanded", Doc: "Show or hide the disbanded rooms", Default: []string{"tab"}},
	{ID: "rooms.approve", Context: roomsContext, Label: "approve once", Doc: "Let the member run what it asks to, this once",
		Default: []string{"y"}},
	{ID: "rooms.deny", Context: roomsContext, Label: "deny", Doc: "Refuse the member what it asks to run", Default: []string{"n"}},
	{ID: "rooms.retry", Context: roomsContext, Label: "retry", Doc: "Retry the selected reply", Default: []string{"r"}},
	{ID: "rooms.discard", Context: roomsContext, Label: "discard", Doc: "Skip the selected reply and continue the discussion",
		Default: []string{"d"}},
	{ID: "rooms.save", Context: roomsContext, Label: "save", Doc: "Save the selected file to the current folder",
		Default: []string{"w"}},
	// The room's keys follow the leader, as a macOS terminal types a character for an alt chord
	{ID: "rooms.room.page", Context: roomContext, Label: "room",
		Doc: "Open the room page: pending items, members, files and actions"},
	{ID: "rooms.room.attach", Context: roomContext, Label: "attach", Doc: "Attach a local file to the next message"},
	{ID: "rooms.room.detach", Context: roomContext, Label: "drop files", Doc: "Take the files attached to the next message off it"},
	{ID: "rooms.room.files", Context: roomContext, Label: "files", Doc: "Open or save a file from the room's messages"},
	{ID: "rooms.room.continue", Context: roomContext, Label: "continue", Doc: "Continue the paused discussion"},
	{ID: "rooms.room.stop", Context: roomContext, Label: "stop", Doc: "Stop the work in the room"},
	keys.Leading("room", "rooms.room.attach", "attach", "Attach a file to the room's next message", "u"),
	keys.Leading("room", "rooms.room.detach", "drop files", "Take the files attached to the next message off it", "U"),
	keys.Leading("room", "rooms.room.files", "files", "Open or save a file from the room's messages", "F"),
	keys.Leading("room", "rooms.room.page", "room", "Open the room page: pending items, members and files", "M", "P"),
	keys.Leading("room", "rooms.room.continue", "continue", "Continue the paused discussion", "G"),
	keys.Leading("room", "rooms.room.stop", "stop", "Stop the work running in the room", "X"),
}

type screens struct{}

func Register(registry *app.Registry) {
	registry.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	d := &desk{service: roomsv1connect.NewRoomsServiceClient(conn), md: render.NewMarkdown()}
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupSessions,
		Order:   25,
		Title:   "Rooms",
		Short:   "Chat with several profiles in one room",
		Slash:   []string{"rooms"},
		Usage:   "[open <room>|<command> ...]",
		Actions: roomsKeys,
		Where:   map[string]string{roomsContext: "rooms", roomContext: "an open room"},
		Open:    func(kit *tui.Kit, argument string) tea.Cmd { return d.at(kit).lobby(argument) },
		// Rebuilds a room window the last run kept, from its key. The room reads its name as it starts
		Reopen: func(kit *tui.Kit, key string, _ json.RawMessage) wm.Card {
			id, ok := strings.CutPrefix(key, roomKey(""))
			if !ok || id == "" {
				return nil
			}
			r := newRoom(d.at(kit), id, "")
			d.rooms = append(d.rooms, r)
			return r
		},
	}}
}

// State shared by the rooms screens: the service, the kit from the first open, the open room windows, the limits the service last
// reported and the markdown renderer for messages
type desk struct {
	kit     *tui.Kit
	service roomsv1connect.RoomsServiceClient
	rooms   []*room
	// Room limits on this computer and the profiles allowed in a new room, nil before the first read
	caps *roomsv1.CapabilitiesResponse
	md   *render.Markdown
}

// Returns the desk, tying it on first use to the kit and registering its report of room windows with the bar
func (d *desk) at(kit *tui.Kit) *desk {
	if d.kit == nil {
		d.kit = kit
		kit.Report(d.report)
	}
	return d
}

// Reads the room limits on this computer and the profiles allowed in a new room, which every card uses once they arrive. A failed read
// changes nothing: a new room, which needs the full limits, reads them itself and says why it could not
func (d *desk) limits() tea.Cmd {
	ctx := d.kit.Env.Ctx
	return tui.Async(func() func() tea.Cmd {
		caps, err := d.service.Capabilities(ctx, &roomsv1.CapabilitiesRequest{})
		if err != nil {
			return nil
		}
		return func() tea.Cmd {
			d.caps = caps
			return nil
		}
	})
}

// Checks a typed room name: empty when its length is allowed, otherwise a sentence stating the length limit
func (d *desk) named(value string) string {
	if most := int(d.caps.GetNameChars()); most > 0 && utf8.RuneCountInString(strings.TrimSpace(value)) > most {
		return "A name takes " + strs.Count(most, "character") + " at most."
	}
	return ""
}

// Window key for a room
func roomKey(id string) string { return "rooms:" + id }

// Opens the room window, or brings it to the front when it is open already
func (d *desk) openRoom(id, name string) tea.Cmd {
	if open, space := d.kit.WM.Find(roomKey(id)); open != nil {
		// A window grouped as a tab in the space shown is opened again where it is, which shows its tab
		if space == d.kit.WM.Active() {
			return d.kit.WM.OpenHere(open)
		}
		return d.kit.WM.Focus(open)
	}
	r := newRoom(d, id, name)
	d.rooms = append(d.rooms, r)
	return d.kit.WM.OpenHere(r)
}

// Reports the room windows to the bar, which asks again only after a room changed its part: a signal for each room that waits on the
// user, stalled, has a reply the user has not read or works, and a bar notice naming the first room outside the focused window that
// waits on the user, with an action that goes to that room
func (d *desk) report(status *wm.Status) {
	focused := d.kit.Focused()
	var first *room
	waiting := 0
	for _, r := range d.rooms {
		signal := r.signal()
		if signal == wm.Idle {
			continue
		}
		status.Cards[r] = signal
		if n := r.waiting(); n > 0 && focused != wm.Card(r) {
			if first == nil {
				first = r
			}
			waiting += n
		}
	}
	if first != nil && status.Notice.Text == "" {
		status.Notice = wm.Notice{Text: first.Title() + ": " + first.asking(), Signal: wm.Blocked, More: waiting - 1,
			Action: "window.attention"}
	}
}

// Session in the front window when the screen opens, used as the target for /rooms commands. Empty when no window is open
func front(kit *tui.Kit) string {
	if sessions := kit.Sessions(); len(sessions) > 0 {
		return sessions[0]
	}
	return ""
}

// Calls the service off the UI loop, showing the busy text along the bottom of the hub meanwhile, and reports the outcome there, or as
// a toast when there is no hub. The follow-up step, like reading the room again, runs after the call whether it succeeded or failed, so
// the screen shows the current state
func act[R any](d *desk, hub *cards.Hub, busy string, call func(ctx context.Context) (R, error), said func(got R) string,
	then func() tea.Cmd) tea.Cmd {
	if hub != nil {
		hub.Busy(busy)
	}
	ctx := d.kit.Env.Ctx
	return tui.Async(func() func() tea.Cmd {
		got, err := call(ctx)
		return func() tea.Cmd {
			var note tea.Cmd
			switch {
			case err != nil:
				note = say(hub, lang.Reason(err), wm.Error)
			default:
				note = say(hub, said(got), wm.Success)
			}
			if then == nil {
				return note
			}
			return tea.Batch(note, then())
		}
	})
}

// Says the text along the bottom of the hub in the weight of the level, or as a toast when there is no hub
func say(hub *cards.Hub, text string, level wm.Level) tea.Cmd {
	if hub == nil {
		return wm.Notify(text, level)
	}
	switch level {
	case wm.Error:
		return hub.Fail(text)
	case wm.Success:
		return hub.Done(text)
	}
	return hub.Say(text, cards.NoteInfo)
}

// Appends the stopped reply count to a change message when the change stopped any replies
func stoppedWith(said string, stopped int32) string {
	if stopped > 0 {
		return said + " " + strs.Count(int(stopped), "reply") + " stopped."
	}
	return said
}

// Converts a stamp to a time, zero when the stamp is nil
func timeOf(stamp *timestamppb.Timestamp) time.Time {
	if stamp == nil {
		return time.Time{}
	}
	return stamp.AsTime()
}

// How long ago a stamp was, short: minutes, hours or days. Empty when the stamp is missing
func ago(stamp *timestamppb.Timestamp) string {
	at := timeOf(stamp)
	if at.IsZero() {
		return ""
	}
	switch since := time.Since(at); {
	case since < time.Hour:
		return strconv.Itoa(max(int(since.Minutes()), 0)) + "m"
	case since < 24*time.Hour:
		return strconv.Itoa(int(since.Hours())) + "h"
	default:
		return strconv.Itoa(int(since.Hours()/24)) + "d"
	}
}

// drawable returns text from the room store, a member, a peer or the rooms service that is safe to draw with its line breaks kept.
// term.SanitizeDisplay removes the escape sequences and control characters that could restyle the screen or hide a line behind a
// carriage return, and term.StripToolMetadata removes the bidi controls that would turn the text around and the TAG characters a terminal
// never shows.
func drawable(text string) string {
	return term.StripToolMetadata(term.SanitizeDisplay(text))
}

// plain returns such text as one line that is safe to draw, as drawable makes it, with every run of spaces and line breaks as one space.
func plain(text string) string {
	return strs.Line(drawable(text))
}

// Display label for a member: its name, otherwise its handle, otherwise its id, the first that is not blank once made safe to draw on one
// line
func label(member *roomsv1.Member) string {
	for _, text := range []string{member.GetName(), member.GetHandle(), member.GetId()} {
		if text = plain(text); text != "" {
			return text
		}
	}
	return ""
}

// Display label for a member with its @handle: the label and a dim @handle, @handle alone when the label is the handle, or the label
// alone when the member has no handle
func called(member *roomsv1.Member, t theme.Theme) string {
	handle, name := plain(member.GetHandle()), label(member)
	switch {
	case handle == "":
		return name
	case name == handle:
		return "@" + handle
	}
	return name + render.Dim(" @"+handle, t)
}

// Short status words for a room: disbanded, otherwise whichever of working, blocked, the waiting count and stalled apply. Nil when the
// room is idle
func glance(found *roomsv1.Room) []string {
	if found.GetDisbanded() != nil {
		return []string{"disbanded"}
	}
	status := found.GetStatus()
	var parts []string
	if status.GetWorking() {
		parts = append(parts, "working")
	}
	if status.GetBlocked() {
		parts = append(parts, "blocked")
	}
	if n := status.GetWaiting(); n > 0 {
		parts = append(parts, strconv.Itoa(int(n))+" waiting")
	}
	if status.GetStalled() {
		parts = append(parts, "stalled")
	}
	return parts
}

// Colours a glance word by its meaning: cool for work in progress, warm for anything that blocks the room or waits on the user, bad for a
// stalled room, dim for a disbanded one
func tint(word string, t theme.Theme) string {
	switch word {
	case "working":
		return render.Cool(word, t)
	case "stalled":
		return render.Bad(word, t)
	case "disbanded":
		return render.Dim(word, t)
	}
	return render.Warm(word, t)
}

// The words of glance in their colours, joined
func tinted(parts []string, t theme.Theme) string {
	painted := make([]string, len(parts))
	for i, part := range parts {
		painted[i] = tint(part, t)
	}
	return strings.Join(painted, render.Dim(" · ", t))
}
