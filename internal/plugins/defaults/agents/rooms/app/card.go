package app

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	roomsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Group headings for rows on a room page
const (
	groupWaiting = "Waiting on you"
	groupRoom    = "Room"
	groupNow     = "Now"
	groupMembers = "Members"
	groupSharing = "Sharing"
	groupFiles   = "Files"
)

// Reply states in the order the page counts them, each with the words shown for it
var standings = []struct{ status, words string }{{queued, "waiting to answer"}, {running, "answering"}, {stopping, "being stopped"},
	{indeterminate, "not known"}, {deferred, "put off"}, {settled, "answered"}, {failed, "failed"}, {cancelled, "stopped"}}

// Room page shown over the room window: pending items, room actions, current member work, the members and the files in the log read
// so far. It shows the room from the last window read, and again after each read
type sheet struct {
	r    *room
	hub  *cards.Hub
	list *cards.List
	// Page rows from the last build, their cells in the form the list keeps, and the theme used for that build
	entries []entry
	rows    [][]string
	look    theme.ID
}

// One page row under its heading: the key for the item it shows, which keeps the cursor on the row when the page is rebuilt, its cells,
// the detail lines below the list, the label for its enter button, what enter does, nil for nothing, and the extra answers it takes
type entry struct {
	key     string
	group   string
	cells   []string
	detail  []string
	verb    string
	use     func() tea.Cmd
	answers []answer
}

// An extra answer a page row takes besides enter: its action, its button label and what it does
type answer struct {
	action string
	label  string
	do     func() tea.Cmd
}

// Opens the room page over its window, placing the cursor on the first row with a key that starts with the at prefix, otherwise on the
// first row, then runs ask along the page bottom when ask is given
func (r *room) page(at string, ask func(s *sheet) tea.Cmd) tea.Cmd {
	kit := r.d.kit
	t := kit.Env.Theme
	s := &sheet{r: r}
	s.list = cards.NewList(kit.Env, cards.ListSpec{
		Title:   r.Title(),
		Glyph:   t.Glyphs.Agent,
		Key:     "rooms.page",
		Context: cards.HubContext,
		Shared:  []string{roomsContext},
		Primary: "hub.use",
		Intro:   s.intro,
		Columns: []render.Column{{}, {Flex: 1}, {}},
		// Returns the rows built at the last read. The slice stays the same until a read or a theme change rebuilds it
		Rows: func() [][]string {
			if s.look != kit.Env.Theme.ID() {
				s.remake()
			}
			return s.rows
		},
		Group: func(i int) string {
			if e := s.at(i); e != nil {
				return e.group
			}
			return ""
		},
		Detail: func(i int) []string {
			if e := s.at(i); e != nil {
				return e.detail
			}
			return nil
		},
		Status: s.status,
		Empty:  func() string { return tui.Waiting(r.loaded, r.err, "No details yet.") },
		Free:   map[string]bool{"hub.rename": true, "hub.remove": true, "hub.refresh": true, "rooms.stop": true, "rooms.continue": true},
		Hints:  func(_ *cards.List, i int) []wm.Hint { return s.hints(i) },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if e := s.at(i); e != nil && e.use != nil {
					return e.use()
				}
				return nil
			},
			"rooms.approve":  s.answering("rooms.approve"),
			"rooms.deny":     s.answering("rooms.deny"),
			"rooms.retry":    s.answering("rooms.retry"),
			"rooms.discard":  s.answering("rooms.discard"),
			"rooms.save":     s.answering("rooms.save"),
			"hub.rename":     func(*cards.List, int) tea.Cmd { return s.rename() },
			"hub.remove":     func(*cards.List, int) tea.Cmd { return s.disband() },
			"rooms.stop":     func(*cards.List, int) tea.Cmd { return s.stop() },
			"rooms.continue": func(*cards.List, int) tea.Cmd { return r.resume(s.hub) },
			"hub.refresh":    func(*cards.List, int) tea.Cmd { return r.load() },
		},
	})
	s.list.ToggleDetail()
	s.remake()
	s.hub = kit.Hub("rooms.page:"+r.id, s.list)
	s.hub.OnClose(func() tea.Cmd {
		if r.sheet == s {
			r.sheet = nil
		}
		return nil
	})
	r.sheet = s
	s.list.Refresh()
	if at != "" {
		if first := slices.IndexFunc(s.entries, func(e entry) bool { return strings.HasPrefix(e.key, at) }); first >= 0 {
			s.list.Select(first)
		}
	}
	cmds := []tea.Cmd{kit.WM.ShowOverlay(s.hub)}
	if ask != nil {
		cmds = append(cmds, ask(s))
	}
	return tea.Batch(cmds...)
}

// Page row i, nil when i is out of range
func (s *sheet) at(i int) *entry {
	if i < 0 || i >= len(s.entries) {
		return nil
	}
	return &s.entries[i]
}

// Handler for an extra answer action: runs it on the selected row, and does nothing on a row without that answer
func (s *sheet) answering(action string) func(*cards.List, int) tea.Cmd {
	return func(_ *cards.List, i int) tea.Cmd {
		e := s.at(i)
		if e == nil {
			return nil
		}
		for _, given := range e.answers {
			if given.action == action {
				return given.do()
			}
		}
		return nil
	}
}

// Shows the room from the last window read, with its name in the title and the cursor kept on the same row
func (s *sheet) show() {
	held := ""
	if e := s.at(s.list.Index()); e != nil {
		held = e.key
	}
	s.remake()
	s.list.Retitle(s.r.Title())
	s.list.Refresh()
	if at := slices.IndexFunc(s.entries, func(e entry) bool { return e.key == held }); at >= 0 {
		s.list.Select(at)
	}
}

// Rebuilds the page rows from the last window read, in the current theme. When the theme and every row are unchanged, the list keeps the
// same row slice, so it neither measures nor paints again
func (s *sheet) remake() {
	look := s.r.d.kit.Env.Theme.ID()
	entries := s.made()
	if s.rows == nil || s.look != look || !slices.EqualFunc(entries, s.entries, alike) {
		s.rows = make([][]string, len(entries))
		for i, e := range entries {
			s.rows[i] = e.cells
		}
	}
	s.entries, s.look = entries, look
}

// Whether two page rows look the same: their keys, headings, cells, detail lines and buttons
func alike(a, b entry) bool {
	return a.key == b.key && a.group == b.group && a.verb == b.verb && (a.use == nil) == (b.use == nil) && slices.Equal(a.cells, b.cells) &&
		slices.Equal(a.detail, b.detail) && slices.EqualFunc(a.answers, b.answers, func(x, y answer) bool {
		return x.action == y.action && x.label == y.label
	})
}

// intro returns the line above the rows: the room's name and id, which stay one line regardless of the room's state.
func (s *sheet) intro() []string {
	r := s.r
	t := r.d.kit.Env.Theme
	return []string{render.Heading(r.Title(), t) + apart + render.Dim(plain(r.id), t)}
}

// status returns the page's trailer: the room's work status and its reply count for each status, so their changes move no row.
func (s *sheet) status() string {
	parts := glance(s.r.found)
	counts := s.r.found.GetStatus().GetCounts()
	var tally []string
	for _, standing := range standings {
		if n := counts[standing.status]; n > 0 {
			tally = append(tally, strconv.Itoa(int(n))+" "+standing.words)
		}
	}
	if len(tally) > 0 {
		parts = append(parts, "replies: "+strings.Join(tally, ", "))
	}
	return strings.Join(parts, " · ")
}

// Buttons for the selected row, then the room buttons while the room is live
func (s *sheet) hints(i int) []wm.Hint {
	var hints []wm.Hint
	if e := s.at(i); e != nil {
		if e.use != nil {
			hints = append(hints, wm.Hint{Action: "hub.use", Label: e.verb})
		}
		for _, given := range e.answers {
			hints = append(hints, wm.Hint{Action: given.action, Label: given.label})
		}
	}
	r := s.r
	if !r.live() {
		return hints
	}
	if r.resumable() {
		hints = append(hints, wm.Hint{Action: "rooms.continue"})
	}
	return append(hints, wm.Hint{Action: "hub.rename", Label: "rename"}, wm.Hint{Action: "rooms.stop"},
		wm.Hint{Action: "hub.remove", Label: "disband"})
}

// Builds the page rows: pending items, room actions, current member work, the members and the log files
func (s *sheet) made() []entry {
	r := s.r
	t := r.d.kit.Env.Theme
	g := t.Glyphs
	var entries []entry
	status := r.found.GetStatus()
	for _, ask := range status.GetApprovals() {
		entries = append(entries, s.approval(ask))
	}
	for _, wait := range status.GetPending() {
		entries = append(entries, s.pending(wait, status.GetError()))
	}
	if pause := status.GetPause(); pause.GetPaused() && r.live() {
		entries = append(entries, s.paused(pause))
	}
	does := func(key, title, about, verb string, use func() tea.Cmd) entry {
		return entry{key: "room:" + key, group: groupRoom, cells: []string{render.Dim(g.Bullet, t), title, render.Dim(about, t)},
			detail: []string{about}, verb: verb, use: use}
	}
	if r.live() {
		entries = append(entries,
			does("attach", "Attach a file", "Attach a local file to the next message", "attach", func() tea.Cmd {
				return r.choose(s.hub)
			}))
		if len(r.attached) > 0 {
			entries = append(entries, does("detach", "Drop the attached files", "Take "+strs.Count(len(r.attached), "file")+
				" off the next message", "drop", func() tea.Cmd {
				return tea.Batch(r.detach(), s.hub.Leave())
			}))
		}
	}
	if len(r.events) > 0 && r.events[0].GetSeq() > 1 {
		entries = append(entries, does("earlier", "Read earlier messages", "Load older log events, "+
			strconv.Itoa(logPage)+" at a time", "read", r.earlier))
	}
	if r.live() {
		entries = append(entries,
			does("rename", "Rename", "Give the room another name", "rename", s.rename),
			does("stop", "Stop the work", "Stop the current reply, the queued replies and every open discussion", "stop", s.stop),
			does("disband", "Disband", "Its work stops, its log stays readable for a while, and it takes no more messages",
				"disband", s.disband))
	}
	for _, task := range status.GetTasks() {
		switch task.GetStatus() {
		case queued, running, stopping:
			entries = append(entries, s.task(task))
		}
	}
	for _, member := range r.found.GetMembers() {
		entries = append(entries, s.member(member))
	}
	entries = append(entries, s.sharing()...)
	for _, kept := range r.files() {
		entries = append(entries, s.file(kept))
	}
	return entries
}

// approval returns the row for a member's approval request: approve once on enter, deny beside it. An answered request waits for the reply
// to take it up.
func (s *sheet) approval(ask *roomsv1.Approval) entry {
	r := s.r
	t := r.d.kit.Env.Theme
	who := r.who(ask.GetMember())
	what := asked(who, ask)
	field := func(name, value string) string { return render.Dim(name+": ", t) + value }
	detail := []string{render.Warm(what, t)}
	// The command shows whole under the other details and keeps its line breaks
	command := strings.TrimSpace(drawable(ask.GetCommand()))
	if title := plain(ask.GetTitle()); title != "" && command != "" {
		detail = append(detail, field("About", title))
	}
	if reason := plain(ask.GetReason()); reason != "" {
		detail = append(detail, field("Why", reason))
	}
	if command != "" {
		detail = append(append(detail, make([]string, space.Gap)...), command)
	}
	if when := strs.Relative(timeOf(ask.GetAsked())); when != "" {
		detail = append(detail, field("Asked", when))
	}
	if until := strs.Relative(timeOf(ask.GetDeadline())); until != "" {
		detail = append(detail, field("Waits until", until))
	}
	e := entry{key: "wait:ask:" + ask.GetMember() + ":" + ask.GetRequest(), group: groupWaiting,
		cells: []string{render.Warm(t.Glyphs.Ask, t), what, render.Dim(ago(ask.GetAsked()), t)}}
	if choice := ask.GetChoice(); choice != "" {
		e.detail = append(detail, render.Dim("You answered "+plain(choice)+". The reply takes it up next.", t))
		return e
	}
	e.detail = detail
	choose := func(choice string) func() tea.Cmd {
		return func() tea.Cmd { return r.d.answer(s.hub, r.id, ask, choice, who, r.load) }
	}
	for _, choice := range ask.GetChoices() {
		switch choice {
		case once:
			e.verb, e.use = "approve once", choose(once)
			e.answers = append(e.answers, answer{action: "rooms.approve", label: "approve once", do: choose(once)})
		case deny:
			e.answers = append(e.answers, answer{action: "rooms.deny", label: "deny", do: choose(deny)})
		}
	}
	return e
}

// pending returns the row for a delayed reply, a reply with an unknown outcome, or a stalled room preparation. Enter retries when the
// row allows a retry, and discard is offered beside it when the row allows a discard
func (s *sheet) pending(wait *roomsv1.Pending, why string) entry {
	r := s.r
	t := r.d.kit.Env.Theme
	who := r.who(wait.GetMember())
	what := waited(who, wait, why)
	paint := render.Warm
	if wait.GetStatus() == stalled {
		paint = render.Bad
	}
	detail := []string{paint(what, t)}
	if since := strs.Relative(timeOf(wait.GetSince())); since != "" {
		detail = append(detail, render.Dim("Waiting since "+since, t))
	}
	e := entry{key: "wait:task:" + wait.GetTask(), group: groupWaiting, cells: []string{paint(t.Glyphs.Warn, t), what,
		render.Dim(ago(wait.GetSince()), t)}, detail: detail}
	if wait.GetRetry() {
		retry := func() tea.Cmd { return r.d.retry(s.hub, r.id, wait, who, r.load) }
		e.verb, e.use = "retry", retry
		e.answers = append(e.answers, answer{action: "rooms.retry", label: "retry", do: retry})
	}
	if wait.GetDiscard() {
		discard := func() tea.Cmd { return r.d.discard(s.hub, s.list, r.id, wait, who, r.load) }
		if e.use == nil {
			e.verb, e.use = "discard", discard
		}
		e.answers = append(e.answers, answer{action: "rooms.discard", label: "discard", do: discard})
	}
	return e
}

// Builds the row for a paused discussion. Enter on the row, or the page Continue key from any row, resumes it under the same round and
// reply limits until it reaches its continue limit
func (s *sheet) paused(pause *roomsv1.Pause) entry {
	r := s.r
	t := r.d.kit.Env.Theme
	most, grants := int(pause.GetMost()), int(pause.GetGrants())
	if grants >= most {
		what := "The discussion paused and has reached its continue limit"
		return entry{key: "wait:pause", group: groupWaiting, cells: []string{render.Warm(t.Glyphs.Warn, t), what, ""},
			detail: []string{render.Warm(what+".", t), render.Dim("A new message starts another discussion.", t)}}
	}
	what := "The discussion paused. Use Continue to resume it."
	left := strconv.Itoa(most-grants) + " of " + strconv.Itoa(most) + " left"
	resume := func() tea.Cmd { return r.resume(s.hub) }
	return entry{key: "wait:pause", group: groupWaiting, cells: []string{render.Warm(t.Glyphs.Warn, t), what, render.Dim(left, t)},
		detail: []string{render.Warm(what, t), render.Dim("It can continue "+strs.Count(most-grants, "more time")+", each time with the "+
			"same round and reply limits.", t)}, verb: "continue", use: resume}
}

// Builds the row for a reply in progress that does not wait on the user: what its member is doing now
func (s *sheet) task(task *roomsv1.Task) entry {
	r := s.r
	t := r.d.kit.Env.Theme
	words := doing(task.GetStatus(), r.who(task.GetMember()))
	mark := render.Dim(t.Glyphs.Hollow, t)
	switch task.GetStatus() {
	case running:
		mark = render.Cool(t.Glyphs.Live, t)
	case stopping:
		mark = render.Warm(t.Glyphs.Live, t)
	}
	since := cmp.Or(ago(task.GetStarted()), ago(task.GetCreated()))
	detail := []string{words}
	if task.GetGeneration() > 1 {
		detail = append(detail, render.Dim("This is its "+strs.Place(int(task.GetGeneration()))+" try.", t))
	}
	if started := strs.Relative(timeOf(task.GetStarted())); started != "" {
		detail = append(detail, render.Dim("Started "+started, t))
	}
	return entry{key: "task:" + task.GetId(), group: groupNow, cells: []string{mark, words, render.Dim(since, t)}, detail: detail}
}

// Builds the row for a member: its name and handle, the profile it uses here or on its peer, a warning when the link to a member on
// another icebath is broken, and what it does now. Enter addresses the member in the message box
func (s *sheet) member(member *roomsv1.Member) entry {
	r := s.r
	t := r.d.kit.Env.Theme
	now := ""
	for _, task := range r.found.GetStatus().GetTasks() {
		if task.GetMember() == member.GetId() {
			now = doing(task.GetStatus(), label(member))
			break
		}
	}
	answers := plain(member.GetProfile())
	detail := []string{called(member, t) + render.Dim(" · answers as the profile "+answers, t)}
	mark := render.Dim(t.Glyphs.Agent, t)
	if peer := member.GetPeer(); peer != "" || member.GetInstallation() != "" {
		answers = cmp.Or(plain(member.GetPeerProfile()), "the default profile") + " on " + cmp.Or(plain(peer), plain(member.GetInstallation()))
		detail = []string{called(member, t) + render.Dim(" · answers as "+answers, t)}
		if broken := linked(member); broken != "" {
			mark = render.Warm(t.Glyphs.Warn, t)
			detail = append(detail, render.Warm(label(member)+" "+broken+". "+strs.Full(plain(member.GetLinkError())), t))
		}
	}
	if now != "" {
		detail = append(detail, now)
	}
	e := entry{key: "member:" + member.GetId(), group: groupMembers, cells: []string{mark, called(member, t), render.Dim(answers, t)},
		detail: detail}
	if r.live() {
		e.verb = "address"
		e.use = func() tea.Cmd { return tea.Batch(s.hub.Leave(), r.mention(plain(member.GetHandle()))) }
	}
	return e
}

// Builds the row for a file attached to a logged message: enter opens a picture or text file, with save beside it, and saves any other
// kind
func (s *sheet) file(kept logged) entry {
	t := s.r.d.kit.Env.Theme
	file := kept.file
	name := plain(file.GetName())
	about := strings.Join(slices.DeleteFunc([]string{strs.Bytes(file.GetSize()), kept.from, ago(kept.at)}, func(part string) bool {
		return part == ""
	}), " · ")
	detail := []string{render.Heading(name, t), render.Dim(strings.Join(slices.DeleteFunc([]string{plain(file.GetKind()), plain(file.GetMime()),
		strs.Bytes(file.GetSize())}, func(part string) bool { return part == "" }), " · "), t)}
	if kept.from != "" {
		detail = append(detail, render.Dim(strings.TrimSpace("Sent by "+kept.from+" "+strs.Relative(timeOf(kept.at))), t))
	}
	save := func() tea.Cmd { return s.save(file) }
	e := entry{key: "file:" + file.GetId(), group: groupFiles, cells: []string{render.Warm(t.Glyphs.Attach, t), name,
		render.Dim(about, t)}, detail: detail, verb: "save", use: save}
	if opens(file) {
		e.verb, e.use = "open", func() tea.Cmd { return s.open(file) }
		e.answers = []answer{{action: "rooms.save", label: "save", do: save}}
	}
	return e
}

// Asks the new name of the room and gives it to the room
func (s *sheet) rename() tea.Cmd {
	r := s.r
	if !r.live() {
		return s.hub.Fail(r.shut())
	}
	return r.d.rename(s.hub, r.id, r.Title(), r.load)
}

// Stops the room work after the question along the bottom of the page
func (s *sheet) stop() tea.Cmd {
	r := s.r
	if !r.live() {
		return s.hub.Fail(r.shut())
	}
	return r.d.stop(s.hub, s.list, r.id, r.Title(), r.load)
}

// Disbands the room for good after the question along the bottom of the page
func (s *sheet) disband() tea.Cmd {
	r := s.r
	if !r.live() {
		return s.hub.Fail(r.shut())
	}
	return r.d.disband(s.hub, s.list, r.id, r.Title(), r.load)
}

// Stops the room work after the question asked along the bottom of the list, saying how many replies it stopped
func (d *desk) stop(hub *cards.Hub, on *cards.List, id, name string, then func() tea.Cmd) tea.Cmd {
	// One id for this stop, so a stop asked again after its answer was lost changes nothing more
	cancel := "stop:" + strs.Random(16)
	question := cards.Question{Text: "Stop the work in " + name + "? The current reply, the queued replies and every open " +
		"discussion are stopped.", Verb: "Stop"}
	on.Confirm(question, func() tea.Cmd {
		return act(d, hub, "Stopping the work...", func(ctx context.Context) (*roomsv1.StopResponse, error) {
			return d.service.Stop(ctx, &roomsv1.StopRequest{Room: id, Id: cancel})
		}, func(stopped *roomsv1.StopResponse) string {
			return stoppedWith("Stopped the work in "+name+".", stopped.GetStopped())
		}, then)
	})
	return hub.PopTo(on)
}

// Disbands the room for good after the question asked along the bottom of the list
func (d *desk) disband(hub *cards.Hub, on *cards.List, id, name string, then func() tea.Cmd) tea.Cmd {
	on.Confirm(cards.Question{Text: "Disband " + name + " for good?", Verb: "Disband", Deletes: true}, func() tea.Cmd {
		return act(d, hub, "Disbanding...", func(ctx context.Context) (*roomsv1.DisbandResponse, error) {
			return d.service.Disband(ctx, &roomsv1.DisbandRequest{Room: id})
		}, func(gone *roomsv1.DisbandResponse) string {
			switch {
			case gone.GetExpired():
				return logGone
			case gone.GetExisted():
				return name + " was disbanded already."
			}
			return stoppedWith("Disbanded "+name+".", gone.GetStopped())
		}, then)
	})
	return hub.PopTo(on)
}

// Asks the new name of the room over the hub and gives it to the room
func (d *desk) rename(hub *cards.Hub, id, name string, then func() tea.Cmd) tea.Cmd {
	// One id for this renaming, so one asked again after its answer was lost changes nothing more
	event := "rename:" + strs.Random(16)
	field := cards.Field{Label: "Name", Value: name, Select: true, Help: "Room name", Check: d.named}
	return d.kit.Ask(hub, "Rename "+name, field, "Rename", func(text string) tea.Cmd {
		if text == name {
			return nil
		}
		return act(d, hub, "Renaming...", func(ctx context.Context) (*roomsv1.RenameResponse, error) {
			return d.service.Rename(ctx, &roomsv1.RenameRequest{Room: id, Name: text, Id: event})
		}, func(renamed *roomsv1.RenameResponse) string {
			return "Renamed to " + cmp.Or(renamed.GetRoom().GetName(), text) + "."
		}, then)
	})
}

// Resumes a paused discussion under the same round and reply limits
func (d *desk) resume(hub *cards.Hub, id, discussion string, then func() tea.Cmd) tea.Cmd {
	return act(d, hub, "Letting the discussion go on...", func(ctx context.Context) (*roomsv1.ContinueResponse, error) {
		return d.service.Continue(ctx, &roomsv1.ContinueRequest{Room: id, Discussion: discussion})
	}, func(*roomsv1.ContinueResponse) string { return "Discussion resumed." }, then)
}

// Answers a member's approval request so its reply can go ahead
func (d *desk) answer(hub *cards.Hub, id string, ask *roomsv1.Approval, choice, who string, then func() tea.Cmd) tea.Cmd {
	request := &roomsv1.ApproveRequest{Room: id, Member: ask.GetMember(), Task: ask.GetTask(), Generation: ask.GetGeneration(),
		Request: ask.GetRequest(), Choice: choice}
	said := "Approved it once for " + who + "."
	if choice == deny {
		said = "Denied it to " + who + "."
	}
	return act(d, hub, "Answering "+who+"...", func(ctx context.Context) (*roomsv1.ApproveResponse, error) {
		return d.service.Approve(ctx, request)
	}, func(*roomsv1.ApproveResponse) string { return said }, then)
}

// Retries a deferred reply, or a stalled room preparation, in the state the row showed
func (d *desk) retry(hub *cards.Hub, id string, wait *roomsv1.Pending, who string, then func() tea.Cmd) tea.Cmd {
	said := "Retrying the reply from " + who + "."
	if wait.GetStatus() == stalled {
		said = "Trying again to give the members their replies."
	}
	request := &roomsv1.RetryRequest{Room: id, Task: wait.GetTask(), Generation: wait.GetGeneration(), Cancels: wait.GetCancels()}
	return act(d, hub, "Trying again...", func(ctx context.Context) (*roomsv1.RetryResponse, error) {
		return d.service.Retry(ctx, request)
	}, func(*roomsv1.RetryResponse) string { return said }, then)
}

// Discards a deferred reply or a reply with an unknown outcome after the question asked along the bottom of the list, so the discussion
// continues without it
func (d *desk) discard(hub *cards.Hub, on *cards.List, id string, wait *roomsv1.Pending, who string, then func() tea.Cmd) tea.Cmd {
	request := &roomsv1.DiscardRequest{Room: id, Task: wait.GetTask(), Generation: wait.GetGeneration(), Cancels: wait.GetCancels()}
	on.Confirm(cards.Question{Text: "Discard the reply from " + who + "? The discussion continues without it.", Verb: "Discard", Deletes: true},
		func() tea.Cmd {
			return act(d, hub, "Discarding...", func(ctx context.Context) (*roomsv1.DiscardResponse, error) {
				return d.service.Discard(ctx, request)
			}, func(*roomsv1.DiscardResponse) string { return "Discarded the reply from " + who + "." }, then)
		})
	return hub.PopTo(on)
}
