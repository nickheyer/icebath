package app

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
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

// Screen is the TUI screen ID for Rooms.
const Screen = "rooms"

// Keymap contexts for the rooms list/page and open room windows
const (
	roomsContext = "rooms"
	roomContext  = "rooms.room"
)

// Polling intervals for the room list and open room windows
const (
	listEvery = 2 * time.Second
	roomEvery = time.Second
)

// Number of log events fetched per page when opening or scrolling up
const logPage = 100

// Task and pending-item status strings returned by the service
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

// Approval response values accepted by the service
const (
	once = "once"
	deny = "deny"
)

// roomsKeys lists the Rooms screen actions, built the first time the screen is made.
var roomsKeys = sync.OnceValue(func() []keys.Action {
	return []keys.Action{
		{ID: "rooms.stop", Context: roomsContext, Label: "stop", Doc: "Stop the work in the selected room", Default: []string{"s"}},
		{ID: "rooms.continue", Context: roomsContext, Label: "continue", Doc: "Continue the paused discussion", Default: []string{"c"}},
		{ID: "rooms.disbanded", Context: roomsContext, Label: "disbanded", Doc: "Show or hide disbanded rooms", Default: []string{"tab"}},
		{ID: "rooms.approve", Context: roomsContext, Label: "approve once", Doc: "Approve the member's request once",
			Default: []string{"y"}},
		{ID: "rooms.deny", Context: roomsContext, Label: "deny", Doc: "Deny the member's request", Default: []string{"n"}},
		{ID: "rooms.retry", Context: roomsContext, Label: "retry", Doc: "Retry the selected reply", Default: []string{"r"}},
		{ID: "rooms.discard", Context: roomsContext, Label: "discard", Doc: "Discard the selected reply and continue",
			Default: []string{"d"}},
		{ID: "rooms.save", Context: roomsContext, Label: "save", Doc: "Save the selected file to the working directory",
			Default: []string{"w"}},
		// Leader-chorded actions for open room windows (avoids macOS Alt-key character issues)
		{ID: "rooms.room.page", Context: roomContext, Label: "room",
			Doc: "Open the room page: pending items, members, files, and actions"},
		{ID: "rooms.room.attach", Context: roomContext, Label: "attach", Doc: "Attach a local file to the next message"},
		{ID: "rooms.room.detach", Context: roomContext, Label: "drop files", Doc: "Remove files attached to the next message"},
		{ID: "rooms.room.files", Context: roomContext, Label: "files", Doc: "Open or save a file from room messages"},
		{ID: "rooms.room.continue", Context: roomContext, Label: "continue", Doc: "Continue the paused discussion"},
		{ID: "rooms.room.stop", Context: roomContext, Label: "stop", Doc: "Stop the work in the room"},
		keys.Leading("room", "rooms.room.attach", "attach", "Attach a file to the next message", "u"),
		keys.Leading("room", "rooms.room.detach", "drop files", "Remove files attached to the next message", "U"),
		keys.Leading("room", "rooms.room.files", "files", "Open or save a file from room messages", "F"),
		keys.Leading("room", "rooms.room.page", "room", "Open the room page: pending items, members, and files", "M", "P"),
		keys.Leading("room", "rooms.room.continue", "continue", "Continue the paused discussion", "G"),
		keys.Leading("room", "rooms.room.stop", "stop", "Stop the work running in the room", "X"),
	}
})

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
		Actions: roomsKeys(),
		Where:   map[string]string{roomsContext: "rooms", roomContext: "an open room"},
		Open:    func(kit *tui.Kit, argument string) tea.Cmd { return d.at(kit).lobby(argument) },
		// Restore a persisted room window from its key; its title loads asynchronously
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

// Shared state across all rooms UI views
type desk struct {
	kit     *tui.Kit
	service roomsv1connect.RoomsServiceClient
	rooms   []*room
	// Cached room capabilities and seatable profiles, nil before first fetch
	caps *roomsv1.CapabilitiesResponse
	md   *render.Markdown
}

// Binds the desk to kit and registers its status bar reporter for the active run.
func (d *desk) at(kit *tui.Kit) *desk {
	if kit != nil && kit.WM != nil && d.kit != kit {
		d.kit = kit
		kit.Report(d.report)
	}
	return d
}

// Prefetches room capabilities and allowed profiles asynchronously; room creation handles explicit fetch errors itself.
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

// Validates a room name against the character limit, returning an error message or empty string.
func (d *desk) named(value string) string {
	if most := int(d.caps.GetNameChars()); most > 0 && utf8.RuneCountInString(strings.TrimSpace(value)) > most {
		return "Name cannot exceed " + strs.Count(most, "character") + "."
	}
	return ""
}

// Returns the window manager key for a room ID.
func roomKey(id string) string { return "rooms:" + id }

// Focuses an already-open room window or opens a new one.
func (d *desk) openRoom(id, name string) tea.Cmd {
	if open, space := d.kit.WM.Find(roomKey(id)); open != nil {
		// Re-open within the active workspace to select its tab
		if space == d.kit.WM.Active() {
			return d.kit.WM.OpenHere(open)
		}
		return d.kit.WM.Focus(open)
	}
	r := newRoom(d, id, name)
	d.rooms = append(d.rooms, r)
	return d.kit.WM.OpenHere(r)
}

// Reports per-window attention signals and the first unfocused waiting room notice to the status bar.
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

// Returns the focused session ID when the screen opens, or empty string if none.
func front(kit *tui.Kit) string {
	if sessions := kit.Sessions(); len(sessions) > 0 {
		return sessions[0]
	}
	return ""
}

// Executes an async RPC call with a busy indicator, shows the result in hub (or a toast), and runs then afterward.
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

// Displays text in hub's footer or as a global notification toast when hub is nil.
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

// Appends the count of stopped replies to a status message when non-zero.
func stoppedWith(said string, stopped int32) string {
	if stopped > 0 {
		return said + " " + strs.Count(int(stopped), "reply") + " stopped."
	}
	return said
}

// Converts a protobuf timestamp to time.Time, returning the zero time for nil.
func timeOf(stamp *timestamppb.Timestamp) time.Time {
	if stamp == nil {
		return time.Time{}
	}
	return stamp.AsTime()
}

// Formats a timestamp as a compact relative duration (e.g. 5m, 2h, 3d), or empty string if zero.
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

// Sanitizes untrusted room, member, or peer text for safe multi-line terminal rendering.
func drawable(text string) string {
	return term.CleanText(text)
}

// Sanitizes untrusted text and collapses whitespace and newlines into a single line.
func plain(text string) string {
	return strs.Line(drawable(text))
}

// Returns a sanitized single-line display name for a room member (name, handle, or ID).
func label(member *roomsv1.Member) string {
	for _, text := range []string{member.GetName(), member.GetHandle(), member.GetId()} {
		if text = plain(text); text != "" {
			return text
		}
	}
	return ""
}

// Formats a member's display name alongside its dimmed @handle when distinct.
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

// Returns short status badges for a room (disbanded, working, blocked, waiting, stalled).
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

// Styles a glance status word with its semantic theme color.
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

// Colors and joins glance status badges.
func tinted(parts []string, t theme.Theme) string {
	painted := make([]string, len(parts))
	for i, part := range parts {
		painted[i] = tint(part, t)
	}
	return strings.Join(painted, render.Dim(" · ", t))
}
