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
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the rooms
const Screen = "rooms"

// Keymap contexts: the rows of the list of rooms and of the page of a room, and the window of an open room
const (
	roomsContext = "rooms"
	roomContext  = "rooms.room"
)

// How often the rooms are read again while their list is the view on top, and a room while its window is in the space shown
const (
	listEvery = 2 * time.Second
	roomEvery = time.Second
)

// Events one read of the log of a room asks for: the newest as its window opens, and as many before them each time the person reads back
const logPage = 100

// Standings of a reply and of what waits on the person, as the service names them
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

// Answers an approval of a member takes, as the service names them
const (
	once = "once"
	deny = "deny"
)

var roomsKeys = []keys.Action{
	{ID: "rooms.stop", Context: roomsContext, Label: "stop", Doc: "Stop the work in the room in hand", Default: []string{"s"}},
	{ID: "rooms.continue", Context: roomsContext, Label: "continue", Doc: "Let the discussion that paused go on", Default: []string{"c"}},
	{ID: "rooms.disbanded", Context: roomsContext, Label: "disbanded", Doc: "Show or hide the disbanded rooms", Default: []string{"tab"}},
	{ID: "rooms.approve", Context: roomsContext, Label: "approve once", Doc: "Let the member run what it asks to, this once",
		Default: []string{"y"}},
	{ID: "rooms.deny", Context: roomsContext, Label: "deny", Doc: "Refuse the member what it asks to run", Default: []string{"n"}},
	{ID: "rooms.retry", Context: roomsContext, Label: "retry", Doc: "Have the reply in hand tried again", Default: []string{"r"}},
	{ID: "rooms.discard", Context: roomsContext, Label: "discard", Doc: "Let go of the reply in hand, so the discussion goes on without it",
		Default: []string{"d"}},
	{ID: "rooms.save", Context: roomsContext, Label: "save", Doc: "Save the file in hand in the folder this window works in",
		Default: []string{"w"}},
	{ID: "rooms.room.page", Context: roomContext, Label: "room",
		Doc:     "Open the page of the room: what waits on you, its members, its files and what can be done with it",
		Default: []string{"alt+p"}},
	{ID: "rooms.room.attach", Context: roomContext, Label: "attach", Doc: "Attach a file of this computer to the next message",
		Default: []string{"alt+a"}},
	{ID: "rooms.room.detach", Context: roomContext, Label: "drop files", Doc: "Take the files attached to the next message off it",
		Default: []string{"alt+shift+a"}},
	{ID: "rooms.room.files", Context: roomContext, Label: "files", Doc: "Open or save a file of the messages of the room"},
	{ID: "rooms.room.continue", Context: roomContext, Label: "continue", Doc: "Let the discussion that paused go on",
		Default: []string{"alt+c"}},
	{ID: "rooms.room.stop", Context: roomContext, Label: "stop", Doc: "Stop the work in the room", Default: []string{"alt+x"}},
	// Keys after the leader of an open room, as alpha has them; its page holds what waits in the room as well as its menu
	keys.Leading("room", "rooms.room.attach", "attach", "Attach a file to the next message of the room", "u"),
	keys.Leading("room", "rooms.room.files", "files", "Open or save a file of the messages of the room", "F"),
	keys.Leading("room", "rooms.room.page", "room", "Open the page of the room: what waits on you, its members and files", "M", "P"),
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
		Short:   "Rooms where several profiles answer you together, one after another",
		Slash:   []string{"rooms"},
		Usage:   "[open <room>|<command> …]",
		Actions: roomsKeys,
		Where:   map[string]string{roomsContext: "rooms", roomContext: "an open room"},
		Open:    func(kit *tui.Kit, argument string) tea.Cmd { return d.at(kit).lobby(argument) },
		// The window of a room of the windows the last run kept, made again on the room, which reads its name as it starts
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

// What the screens of the rooms share: the service, the kit they were opened on, the windows of the rooms open now, the limits the
// service last told and the markdown the messages are drawn with
type desk struct {
	kit     *tui.Kit
	service roomsv1connect.RoomsServiceClient
	rooms   []*room
	// What the rooms of this computer keep at most and the profiles a new room may seat, nil before the first read
	caps *roomsv1.CapabilitiesResponse
	md   *render.Markdown
}

// The desk on the kit it was first opened on, which the bar asks for what the windows of the rooms show on it
func (d *desk) at(kit *tui.Kit) *desk {
	if d.kit == nil {
		d.kit = kit
		kit.Report(d.report)
	}
	return d
}

// Reads what the rooms of this computer keep at most and the profiles a new room may seat, which every card draws with once it came. A
// read that fails changes nothing: what needs the limits whole, such as a new room, reads them itself and says why it could not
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

// What a check of a name as typed says of it: nothing for one the rooms take, else how long a name may be
func (d *desk) named(value string) string {
	if most := int(d.caps.GetNameChars()); most > 0 && utf8.RuneCountInString(strings.TrimSpace(value)) > most {
		return "A name takes " + strs.Count(most, "character") + " at most."
	}
	return ""
}

// Key of the window of a room
func roomKey(id string) string { return "rooms:" + id }

// Opens the window of the room, or brings the one open already to the front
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

// What the windows of the rooms show on the bar, asked for on every frame: each space holding a room that waits on the person, stalled,
// holds a reply the person has not read or works reads so, and the first room outside the window in hand that waits on the person is
// named in the field of the bar, which goes to it
func (d *desk) report(status *wm.Status) {
	focused := d.kit.Focused()
	var first *room
	waiting := 0
	for _, r := range d.rooms {
		signal := r.signal()
		if signal == wm.Idle {
			continue
		}
		space := d.kit.WM.WorkspaceOf(r)
		if space == nil {
			continue
		}
		if lane := status.Lanes[space]; signal > lane.Signal {
			lane.Signal = signal
			status.Lanes[space] = lane
		}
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

// Session of the chat in front as the screen opens, which words of /rooms are run for; empty when no chat is open
func front(kit *tui.Kit) string {
	if sessions := kit.Sessions(); len(sessions) > 0 {
		return sessions[0]
	}
	return ""
}

// Calls the service off the UI loop and says what came of it: along the bottom of the hub, with what goes on meanwhile, or as a toast
// for no hub. What follows the change, such as reading the room again, runs after it whether it went through or not, so what shows is
// what holds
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
				note = say(hub, tui.Reason(err), wm.Error)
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

// Says the text along the bottom of the hub in the weight of the level, or as a toast for no hub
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

// What a change that stopped replies says, with how many it stopped when it stopped any
func stoppedWith(said string, stopped int32) string {
	if stopped > 0 {
		return said + " " + strs.Count(int(stopped), "reply") + " stopped."
	}
	return said
}

// Time of a stamp, zero for none
func timeOf(stamp *timestamppb.Timestamp) time.Time {
	if stamp == nil {
		return time.Time{}
	}
	return stamp.AsTime()
}

// How long ago a time was, short: minutes, hours or days; empty for none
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

// What a person reads for a member: its name, else its handle, else its id
func label(member *roomsv1.Member) string {
	for _, text := range []string{member.GetName(), member.GetHandle(), member.GetId()} {
		if text = strings.TrimSpace(text); text != "" {
			return text
		}
	}
	return ""
}

// What a person reads for a member with the handle it is addressed by: its name and @handle, or @handle alone for a member with no name
// of its own
func called(member *roomsv1.Member, t theme.Theme) string {
	handle, name := member.GetHandle(), label(member)
	switch {
	case handle == "":
		return name
	case name == handle:
		return "@" + handle
	}
	return name + render.Dim(" @"+handle, t)
}

// How the work of a room stands at a glance, in its words: disbanded, else working, blocked, how many things wait on the person and
// stalled, those that hold; none for a room at rest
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

// A word of glance in the colour of what it says: cool for work going on, warm for what holds the room up or waits on the person, bad for a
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
