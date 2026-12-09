package app

import (
	"cmp"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"google.golang.org/protobuf/proto"

	roomsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Room list dialog: each room with its members and a glance at its work, read again every two seconds while the list is the top view.
// Enter opens the room in a separate window
type lobby struct {
	d    *desk
	hub  *cards.Hub
	list *cards.List
	// Session in the front window when the list opened, used as the target for /rooms commands
	chat string
	// Rooms from the last read with live rooms first, and whether disbanded rooms with kept logs are shown
	rooms     []*roomsv1.Room
	disbanded bool
	loaded    bool
	err       error
	watching  bool
	// A read passed the list by while another view covered it or the dialog was out of view, so it is read once it is back on top
	stale bool
	// Count of the reads asked, and the newest one shown, so a read that answers after a later one is dropped
	asked, heard int
	// Count of the times the rooms changed, and the rows as last made
	gen   int
	table table
}

// List rows from the last build and their inputs: the data generation, the theme and the build time, since the rows show how long ago
// things happened. Rebuilt rows equal to the previous ones are returned as the previous slice, so the list sees no change
type table struct {
	ok   bool
	gen  int
	look theme.ID
	at   time.Time
	rows [][]string
}

// The rows, made by build only once the generation or the look changed since they were last made, or a second went by
func (t *table) of(gen int, look theme.ID, build func() [][]string) [][]string {
	now := time.Now()
	same := t.ok && t.gen == gen && t.look == look
	if same && now.Sub(t.at) < time.Second {
		return t.rows
	}
	rows := build()
	if same && slices.EqualFunc(rows, t.rows, func(a, b []string) bool { return slices.Equal(a, b) }) {
		t.at = now
		return t.rows
	}
	t.ok, t.gen, t.look, t.at, t.rows = true, gen, look, now, rows
	return rows
}

// Opens the list of the rooms. Words after /rooms run as its command does and show what they answered on a page over the list. Open and a
// room, by its id or by the name of one live room, opens that room
func (d *desk) lobby(argument string) tea.Cmd {
	l := &lobby{d: d, chat: front(d.kit)}
	t := d.kit.Env.Theme
	l.list = cards.NewList(d.kit.Env, cards.ListSpec{
		Title:   "Rooms",
		Glyph:   t.Glyphs.Sessions,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{roomsContext},
		Primary: "hub.use",
		Columns: []render.Column{{}, {Flex: 1, Rank: render.Stays}, {Flex: 1, Rank: -1}, {}, {Right: true}},
		// The rows are made again only once the rooms or the look changed, and once a second for how long ago each changed
		Rows:  func() [][]string { return l.table.of(l.gen, d.kit.Env.Theme.ID(), l.made) },
		Group: func(i int) string { return l.group(l.room(i)) },
		// A search also finds a room by its id and by member handles and profiles
		Words: func(i int) string {
			found := l.room(i)
			words := []string{found.GetId()}
			for _, member := range found.GetMembers() {
				words = append(words, member.GetHandle(), member.GetProfile())
			}
			return strings.Join(words, " ")
		},
		Detail: func(i int) []string { return l.detail(l.room(i)) },
		Status: l.status,
		Empty: func() string {
			if !l.loaded {
				// The hub's foot shows the first read's spinner.
				return ""
			}
			return tui.Waiting(l.loaded, l.err, "No rooms yet.")
		},
		// The list back on top is read at once when a read passed it by while it was covered
		OnFocus: func(*cards.List) tea.Cmd {
			if !l.stale {
				return l.watch()
			}
			l.stale = false
			return tea.Batch(l.watch(), l.load(nil))
		},
		Free:  map[string]bool{"hub.add": true, "hub.refresh": true, "rooms.disbanded": true},
		Hints: func(_ *cards.List, i int) []wm.Hint { return l.hints(i) },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": l.with(l.enter),
			"hub.add": func(*cards.List, int) tea.Cmd { return d.create(l.hub) },
			"hub.rename": l.with(l.live(func(found *roomsv1.Room) tea.Cmd {
				return d.rename(l.hub, found.GetId(), plain(found.GetName()), l.reload)
			})),
			"hub.remove": l.with(l.live(func(found *roomsv1.Room) tea.Cmd {
				return d.disband(l.hub, l.list, found.GetId(), plain(found.GetName()), l.reload)
			})),
			"rooms.stop": l.with(l.live(func(found *roomsv1.Room) tea.Cmd {
				return d.stop(l.hub, l.list, found.GetId(), plain(found.GetName()), l.reload)
			})),
			"rooms.disbanded": func(*cards.List, int) tea.Cmd {
				l.disbanded = !l.disbanded
				return l.reread()
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return l.reread() },
		},
	})
	l.list.ToggleDetail()
	hub, cmd := d.kit.Show(Screen, l.list)
	l.hub = hub
	l.hub.Busy("Reading the rooms...")
	var then func() tea.Cmd
	words := strings.TrimSpace(argument)
	switch first, rest, _ := strings.Cut(words, " "); {
	case words == "":
	case first == "open" && strings.TrimSpace(rest) != "":
		then = func() tea.Cmd { return l.find(strings.TrimSpace(rest)) }
	default:
		then = func() tea.Cmd { return l.command(words) }
	}
	return tea.Batch(cmd, l.load(then), l.watch(), d.limits())
}

// Room on row i, nil when i is out of range
func (l *lobby) room(i int) *roomsv1.Room {
	if i < 0 || i >= len(l.rooms) {
		return nil
	}
	return l.rooms[i]
}

// Wraps an action to run on the room in the selected row, doing nothing when no row is selected
func (l *lobby) with(do func(found *roomsv1.Room) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(_ *cards.List, i int) tea.Cmd {
		if found := l.room(i); found != nil {
			return do(found)
		}
		return nil
	}
}

// Action on a room that lives, a disbanded one said to take it no more
func (l *lobby) live(do func(found *roomsv1.Room) tea.Cmd) func(found *roomsv1.Room) tea.Cmd {
	return func(found *roomsv1.Room) tea.Cmd {
		if found.GetDisbanded() != nil {
			return l.hub.Fail(cmp.Or(found.GetName(), found.GetId()) + " has been disbanded and can't be changed.")
		}
		return do(found)
	}
}

// Opens the room in a separate window and closes the list dialog
func (l *lobby) enter(found *roomsv1.Room) tea.Cmd {
	return tea.Batch(l.hub.Leave(), l.d.openRoom(found.GetId(), found.GetName()))
}

// Group heading for a room: live rooms, rooms shared with the user, then disbanded rooms while they are shown
func (l *lobby) group(found *roomsv1.Room) string {
	switch {
	case found == nil:
		return ""
	case found.GetDisbanded() != nil:
		return "Disbanded"
	case found.GetReplica():
		return "Shared with you"
	}
	return "Rooms"
}

// Reads every page of rooms again, keeps the cursor on the same room, then runs then. A read for a different room set than the list
// shows is dropped, and so is a read that answers after a later read
func (l *lobby) load(then func() tea.Cmd) tea.Cmd {
	l.asked++
	at, disbanded, before := l.asked, l.disbanded, l.rooms
	ctx := l.d.kit.Env.Ctx
	return tui.AsyncTo(l.hub, func() func() tea.Cmd {
		var rooms []*roomsv1.Room
		var err error
		for offset := int32(0); ; {
			page, failed := l.d.service.List(ctx, &roomsv1.ListRequest{Disbanded: disbanded, Offset: offset})
			if failed != nil {
				err = failed
				break
			}
			rooms = append(rooms, page.GetRooms()...)
			if !page.GetMore() || len(page.GetRooms()) == 0 {
				break
			}
			offset += int32(len(page.GetRooms()))
		}
		// Live rooms first, then copies of rooms that other icebaths share, then disbanded rooms, each group in service order, most
		// recently changed first
		place := func(found *roomsv1.Room) int {
			switch {
			case found.GetDisbanded() != nil:
				return 2
			case found.GetReplica():
				return 1
			}
			return 0
		}
		slices.SortStableFunc(rooms, func(a, b *roomsv1.Room) int { return place(a) - place(b) })
		// A read that finds the same rooms the list had when the read was asked changes nothing. The comparison runs here, off the UI loop
		same := err == nil && slices.EqualFunc(rooms, before, func(a, b *roomsv1.Room) bool { return proto.Equal(a, b) })
		return func() tea.Cmd {
			var cmds []tea.Cmd
			if at > l.heard && disbanded == l.disbanded {
				l.heard = at
				if !l.loaded {
					l.hub.Quiet()
				}
				changed := !same || !l.loaded || l.err != nil
				// The first failure after a good read raises its reason as a toast, so the watch's reads do not repeat it
				if err != nil && l.err == nil {
					cmds = append(cmds, l.hub.Fail(lang.Reason(err)))
				}
				l.loaded, l.err = true, err
				switch {
				case err != nil:
					l.list.Refresh()
				case changed:
					held := l.room(l.list.Index()).GetId()
					l.rooms = rooms
					l.gen++
					l.list.Refresh()
					if kept := slices.IndexFunc(l.rooms, func(found *roomsv1.Room) bool { return found.GetId() == held }); kept >= 0 {
						l.list.Select(kept)
					}
				}
			}
			if then != nil {
				cmds = append(cmds, then())
			}
			return tea.Batch(cmds...)
		}
	})
}

// Reads the rooms again after a change, quietly, since the change already reported its outcome
func (l *lobby) reload() tea.Cmd { return l.load(nil) }

// Reads the rooms again on user request, with a busy note along the bottom until the last requested read gets its answer
func (l *lobby) reread() tea.Cmd {
	l.hub.Busy("Reading the rooms...")
	asked := 0
	cmd := l.load(func() tea.Cmd {
		if asked == l.asked {
			l.hub.Quiet()
		}
		return nil
	})
	asked = l.asked
	return cmd
}

// Reads the rooms again every two seconds while the list is the top view in the shown dialog. It stops once the dialog leaves, and the
// list coming back on top starts it again. Only the tick ends the chain and clears the flag, so a dialog that leaves and comes back before
// the tick fires keeps a single chain
func (l *lobby) watch() tea.Cmd {
	if l.watching {
		return nil
	}
	l.watching = true
	return l.tick()
}

func (l *lobby) tick() tea.Cmd {
	return tui.After(l.d.kit.Env.Ctx, listEvery, func() tea.Cmd {
		switch {
		case !l.hub.Shown():
			l.watching, l.stale = false, true
			return nil
		case l.hub.Waiting():
			return l.tick()
		case l.hub.Top() != wm.Card(l.list):
			l.stale = true
			return l.tick()
		}
		return tea.Batch(l.tick(), l.load(nil))
	})
}

// Builds the cells for every room: its status mark, its name, its members, its status words and how long ago it changed
func (l *lobby) made() [][]string {
	t := l.d.kit.Env.Theme
	rows := make([][]string, len(l.rooms))
	for i, found := range l.rooms {
		names := make([]string, len(found.GetMembers()))
		for at, member := range found.GetMembers() {
			names[at] = label(member)
		}
		name := plain(found.GetName())
		if found.GetDisbanded() != nil {
			name = render.Dim(name, t)
		}
		rows[i] = []string{l.mark(found), name, render.Dim(strings.Join(names, ", "), t), tinted(glance(found), t),
			render.Dim(ago(found.GetUpdated()), t)}
	}
	return rows
}

// Status mark for a room: warm for a room that waits on the user or is blocked, bad for a stalled room, cool for a working room, dim for
// an idle or disbanded room
func (l *lobby) mark(found *roomsv1.Room) string {
	t := l.d.kit.Env.Theme
	g := t.Glyphs
	status := found.GetStatus()
	switch {
	case found.GetDisbanded() != nil:
		return render.Dim(g.None, t)
	case status.GetStalled():
		return render.Bad(g.Fail, t)
	case status.GetWaiting() > 0 || status.GetBlocked():
		return render.Warm(g.Live, t)
	case status.GetWorking():
		return render.Cool(g.Live, t)
	}
	return render.Dim(g.Hollow, t)
}

// detail returns the lines under the list for a room: its name and id, its members with their handles and profiles, its work status, its
// stall reason, its log length, and when it was created, last changed and disbanded.
func (l *lobby) detail(found *roomsv1.Room) []string {
	if found == nil {
		return nil
	}
	t := l.d.kit.Env.Theme
	field := func(name, value string) string { return render.Dim(name+": ", t) + value }
	lines := []string{render.Heading(plain(found.GetName()), t) + apart + render.Dim(plain(found.GetId()), t)}
	for _, member := range found.GetMembers() {
		answers := " · profile " + plain(member.GetProfile())
		if peer := member.GetPeer(); peer != "" || member.GetInstallation() != "" {
			answers = " · " + cmp.Or(plain(member.GetPeerProfile()), "the server's own profile") + " of " +
				cmp.Or(plain(peer), plain(member.GetInstallation()))
		}
		line := called(member, t) + render.Dim(answers, t)
		if broken := linked(member); broken != "" {
			line += " " + render.Warm(broken, t)
		}
		lines = append(lines, field("Member", line))
	}
	if found.GetReplica() {
		copied := "A copy from " + cmp.Or(plain(found.GetHome()), plain(found.GetAuthority()))
		if since := ago(found.GetSynced()); since != "" {
			copied += ", synced " + since + " ago"
		}
		if n := int(found.GetQueued()); n > 0 {
			copied += ", " + strs.Count(n, "change") + " queued for it"
		}
		lines = append(lines, render.Cool(copied+".", t))
	}
	for _, share := range found.GetShares() {
		shared := "Shared with " + plain(share.GetPeer())
		if share.GetError() != "" {
			lines = append(lines, field("Sharing", render.Warm(shared+", not synced: "+plain(share.GetError()), t)))
			continue
		}
		lines = append(lines, field("Sharing", shared))
	}
	status := found.GetStatus()
	switch {
	case found.GetDisbanded() != nil:
		lines = append(lines, render.Dim("Permanently closed. The log remains available temporarily.", t))
	case status.GetStalled():
		text := "The members could not be given their replies"
		if why := plain(status.GetError()); why != "" {
			text += ": " + why
		}
		lines = append(lines, render.Bad(text, t))
	}
	if n := int(status.GetWaiting()); n > 0 {
		lines = append(lines, render.Warm(strs.Count(n, "thing")+" waiting on you. Open the room to answer.", t))
	}
	if status.GetBlocked() {
		lines = append(lines, render.Warm("A reply whose outcome is not known, or one being stopped, holds the next ones up.", t))
	}
	if status.GetWorking() {
		lines = append(lines, render.Cool("A member is answering or waits to.", t))
	}
	if latest := found.GetLatest(); latest > 0 {
		lines = append(lines, field("Log", strs.Count(int(latest), "event")))
	}
	if made := strs.Relative(timeOf(found.GetCreated())); made != "" {
		lines = append(lines, field("Made", made))
	}
	if changed := strs.Relative(timeOf(found.GetUpdated())); changed != "" {
		lines = append(lines, field("Changed", changed))
	}
	if gone := strs.Relative(timeOf(found.GetDisbanded())); gone != "" {
		lines = append(lines, field("Disbanded", gone))
	}
	return lines
}

// limits returns the part of the trailer that says when a discussion pauses and how often Continue extends it.
func (l *lobby) limits() string {
	caps := l.d.caps
	if caps == nil {
		return ""
	}
	return "pauses after " + strs.Count(int(caps.GetMaxRounds()), "round") + " or " + strs.Count(int(caps.GetMaxMessages()), "reply") +
		", continues up to " + strs.Count(int(caps.GetMaxContinues()), "time")
}

// Why no room can be made while fewer profiles may be seated than a room takes
func seats(least, seatable int) string {
	return "A room seats at least " + strs.Count(least, "profile") + ", and " + strs.Agreeing(seatable, "profile", "is", "are") +
		" available. Create another with /profiles, allow more profiles in /settings, or add a peer in /peers to seat profiles from " +
		"another icebath."
}

// status returns the list's trailer: how many rooms it shows, whether disbanded rooms are shown, and when a discussion pauses.
func (l *lobby) status() string {
	if !l.loaded {
		return ""
	}
	text := strs.Count(len(l.rooms), "room")
	if l.disbanded {
		text += " · disbanded shown"
	}
	if limits := l.limits(); limits != "" {
		text += " · " + limits
	}
	return text
}

// Buttons for the selected room, then the list buttons
func (l *lobby) hints(i int) []wm.Hint {
	shown := wm.Hint{Action: "rooms.disbanded", Label: "show disbanded"}
	if l.disbanded {
		shown.Label = "hide disbanded"
	}
	list := []wm.Hint{{Action: "hub.add", Label: "new room"}, shown}
	found := l.room(i)
	switch {
	case found == nil:
		return list
	case found.GetDisbanded() != nil:
		return append([]wm.Hint{{Action: "hub.use", Label: "read"}}, list...)
	}
	return append([]wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "hub.rename", Label: "rename"}, {Action: "rooms.stop"},
		{Action: "hub.remove", Label: "disband"}}, list...)
}

// Opens the room matching the words: by id, otherwise the single live room with that name. A room missing from the list is looked up by
// id, including a disbanded room with a kept log
func (l *lobby) find(words string) tea.Cmd {
	var named []*roomsv1.Room
	for _, found := range l.rooms {
		if found.GetId() == words {
			return l.enter(found)
		}
		if found.GetDisbanded() == nil && strings.EqualFold(strings.TrimSpace(found.GetName()), words) {
			named = append(named, found)
		}
	}
	switch len(named) {
	case 1:
		return l.enter(named[0])
	case 0:
		l.hub.Busy("Looking for the room " + plain(words) + "...")
		return tui.Call(l.hub, func() (*roomsv1.StateResponse, error) {
			return l.d.service.State(l.d.kit.Env.Ctx, &roomsv1.StateRequest{Room: words, Disbanded: true})
		}, func(read *roomsv1.StateResponse) tea.Cmd {
			if read.GetRoom().GetId() == "" {
				return l.hub.Fail("Couldn't find a room named " + words + ".")
			}
			l.hub.Quiet()
			return l.enter(read.GetRoom())
		})
	}
	return l.hub.Fail(strs.Count(len(named), "room") + " share the name " + words + ". Choose a room from the list.")
}

// command runs /rooms arguments and reads the list again. Output shows on its own page over the list. A command that fails with a one-line
// output, or that succeeds without output, reports through a toast instead of a page.
func (l *lobby) command(words string) tea.Cmd {
	first, _, _ := strings.Cut(words, " ")
	title := "/rooms " + plain(first)
	l.hub.Busy("Running " + title + "...")
	return tui.Call(l.hub, func() (*roomsv1.CommandResponse, error) {
		return l.d.service.Command(l.d.kit.Env.Ctx, &roomsv1.CommandRequest{Words: words, Session: l.chat})
	}, func(ran *roomsv1.CommandResponse) tea.Cmd {
		l.hub.Quiet()
		lines := printed(ran.GetOutput())
		page := func() tea.Cmd {
			return l.hub.Push(cards.NewPage(l.d.kit.Env, cards.PageSpec{Title: title, Key: "rooms.output", Lines: func(int) []string { return lines }}))
		}
		cmds := []tea.Cmd{l.load(nil)}
		switch {
		case !ran.GetOk() && len(lines) <= 1:
			cmds = append(cmds, l.hub.Fail(cmp.Or(strs.Full(strings.Join(lines, "")), title+" failed.")))
		case !ran.GetOk():
			cmds = append(cmds, page(), l.hub.Fail(title+" failed."))
		case len(lines) == 0:
			cmds = append(cmds, l.hub.Done("Ran "+title+"."))
		default:
			cmds = append(cmds, page())
		}
		return tea.Batch(cmds...)
	})
}

// printed returns the lines of what a /rooms command printed, made safe to draw, since the output can quote room names, member text and
// what a peer said. It returns nil for blank output
func printed(output string) []string {
	output = strings.TrimSpace(drawable(output))
	if output == "" {
		return nil
	}
	return strings.Split(output, "\n")
}
