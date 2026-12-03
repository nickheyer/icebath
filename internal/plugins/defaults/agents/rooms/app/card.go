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
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Headings of the rows of the page of a room
const (
	groupWaiting = "Waiting on you"
	groupRoom    = "Room"
	groupNow     = "Now"
	groupMembers = "Members"
	groupSharing = "Sharing"
	groupFiles   = "Files"
)

// Standings of replies in the order the page counts them, each with its words
var standings = []struct{ status, words string }{{queued, "waiting to answer"}, {running, "answering"}, {stopping, "being stopped"},
	{indeterminate, "not known"}, {deferred, "put off"}, {settled, "answered"}, {failed, "failed"}, {cancelled, "stopped"}}

// The page of a room over its window: what waits on the person, what can be done with the room, what each member does now, the members
// and the files of the log read so far. It shows the room as its window read it last, and again with each read
type sheet struct {
	r    *room
	hub  *cards.Hub
	list *cards.List
	// Rows of the page as last made, their cells as the list holds them, and the look they were made in
	entries []entry
	rows    [][]string
	look    theme.ID
}

// One row of the page under its heading: what it stands for, which keeps the cursor on it as the page is made again, its cells, the lines
// under the list about it, the word of its button and what enter does on it, nothing for nil, and the further answers it takes
type entry struct {
	key     string
	group   string
	cells   []string
	detail  []string
	verb    string
	use     func() tea.Cmd
	answers []answer
}

// An answer a row of the page takes besides enter: its action, the word of its button and what it does
type answer struct {
	action string
	label  string
	do     func() tea.Cmd
}

// Opens the page of the room over its window with the cursor on the first row whose key starts with at, the first row for none, then asks
// along its bottom what ask asks, when given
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
		Columns: []render.Column{{}, {Flex: 1}, {Max: 32}},
		Yield:   []int{2},
		// The rows made as the room was read, handed back as the very rows until a read or the look changes them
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
		Status: func() string { return strings.Join(glance(r.found), " · ") },
		Banner: s.banner,
		Empty: func() string {
			if r.gone != "" {
				return r.gone
			}
			return tui.Waiting(r.loaded, r.err, "Nothing of this room to show.")
		},
		Free:  map[string]bool{"hub.rename": true, "hub.remove": true, "hub.refresh": true, "rooms.stop": true, "rooms.continue": true},
		Hints: func(_ *cards.List, i int) []wm.Hint { return s.hints(i) },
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

// Row i of the page, nil for none
func (s *sheet) at(i int) *entry {
	if i < 0 || i >= len(s.entries) {
		return nil
	}
	return &s.entries[i]
}

// Action of a row's further answer on the row in hand, nothing on a row that takes no such answer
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

// Shows the room as its window read it last, its name in the title and the cursor kept on the row it was on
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

// Makes the rows of the page again from the room as its window read it last, in the look of now. Rows that read as before stay the very
// rows the list holds, so a read that changed nothing of them makes the list neither measure nor paint again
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

// Whether two rows of the page read the same: what they stand for, their heading, cells, lines under the list and buttons
func alike(a, b entry) bool {
	return a.key == b.key && a.group == b.group && a.verb == b.verb && (a.use == nil) == (b.use == nil) && slices.Equal(a.cells, b.cells) &&
		slices.Equal(a.detail, b.detail) && slices.EqualFunc(a.answers, b.answers, func(x, y answer) bool {
		return x.action == y.action && x.label == y.label
	})
}

// Lines above the rows: the name and id of the room, how its work stands and how many replies of each standing it holds
func (s *sheet) intro() []string {
	r := s.r
	t := r.d.kit.Env.Theme
	lines := []string{render.Heading(r.Title(), t) + "  " + render.Dim(r.id, t)}
	if parts := glance(r.found); len(parts) > 0 {
		lines = append(lines, tinted(parts, t))
	}
	counts := r.found.GetStatus().GetCounts()
	var tally []string
	for _, standing := range standings {
		if n := counts[standing.status]; n > 0 {
			tally = append(tally, strconv.Itoa(int(n))+" "+standing.words)
		}
	}
	if len(tally) > 0 {
		lines = append(lines, render.Dim("Replies: "+strings.Join(tally, " · "), t))
	}
	return lines
}

// Line above the rows while the room could not be read again, or can no longer be
func (s *sheet) banner() string {
	r := s.r
	t := r.d.kit.Env.Theme
	switch {
	case r.gone != "":
		return render.Bad(r.gone, t)
	case r.err != nil:
		return render.Warm("The room could not be read again, so the page shows it as it was. "+strs.Full(tui.Reason(r.err)), t)
	}
	return ""
}

// Buttons for the row in hand, then those of the room while it takes them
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

// Rows of the page: what waits on the person, what can be done with the room, what the members do now, the members and the files of the
// log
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
			does("attach", "Attach a file", "Keep a file of this computer in the room for the next message", "attach", func() tea.Cmd {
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
		entries = append(entries, does("earlier", "Read earlier messages", "Read the events of the log before those shown, "+
			strconv.Itoa(logPage)+" at a time", "read", r.earlier))
	}
	if r.live() {
		entries = append(entries,
			does("rename", "Rename", "Give the room another name", "rename", s.rename),
			does("stop", "Stop the work", "Stop the reply under way, those waiting, and every discussion started so far", "stop", s.stop),
			does("disband", "Disband for good", "Its work stops, its log stays readable for a while, and it takes no more messages",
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

// Row of an approval a member asks for: approve once on enter, deny beside it; one answered already waits for the reply to take it up
func (s *sheet) approval(ask *roomsv1.Approval) entry {
	r := s.r
	t := r.d.kit.Env.Theme
	who := r.who(ask.GetMember())
	what := asked(who, ask)
	field := func(name, value string) string { return render.Dim(name+": ", t) + value }
	detail := []string{render.Warm(what, t)}
	if title := strs.Line(ask.GetTitle()); title != "" && strings.TrimSpace(ask.GetCommand()) != "" {
		detail = append(detail, field("About", title))
	}
	if reason := strs.Line(ask.GetReason()); reason != "" {
		detail = append(detail, field("Why", reason))
	}
	if command := strings.TrimSpace(ask.GetCommand()); command != "" {
		detail = append(detail, "", command)
	}
	if when := render.Relative(timeOf(ask.GetAsked())); when != "" {
		detail = append(detail, field("Asked", when))
	}
	if until := render.Relative(timeOf(ask.GetDeadline())); until != "" {
		detail = append(detail, field("Waits until", until))
	}
	e := entry{key: "wait:ask:" + ask.GetMember() + ":" + ask.GetRequest(), group: groupWaiting,
		cells: []string{render.Warm(t.Glyphs.Ask, t), what, render.Dim(ago(ask.GetAsked()), t)}}
	if choice := ask.GetChoice(); choice != "" {
		e.detail = append(detail, render.Dim("You answered "+choice+". The reply takes it up next.", t))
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

// Row of a reply put off, of one whose outcome is not known, or of the preparation of the room that stalled: retry on enter where it
// takes one, discard beside it where it takes that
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
	if since := render.Relative(timeOf(wait.GetSince())); since != "" {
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

// Row of the discussion that paused, which Continue lets go on as long again: enter on it, or the key of Continue of the page anywhere
func (s *sheet) paused(pause *roomsv1.Pause) entry {
	r := s.r
	t := r.d.kit.Env.Theme
	most, grants := int(pause.GetMost()), int(pause.GetGrants())
	if grants >= most {
		what := "The discussion paused, and it went on as often as it may"
		return entry{key: "wait:pause", group: groupWaiting, cells: []string{render.Warm(t.Glyphs.Warn, t), what, ""},
			detail: []string{render.Warm(what+".", t), render.Dim("A new message starts another discussion.", t)}}
	}
	what := "The discussion paused. Continue lets it go on."
	left := strconv.Itoa(most-grants) + " of " + strconv.Itoa(most) + " left"
	resume := func() tea.Cmd { return r.resume(s.hub) }
	return entry{key: "wait:pause", group: groupWaiting, cells: []string{render.Warm(t.Glyphs.Warn, t), what, render.Dim(left, t)},
		detail: []string{render.Warm(what, t), render.Dim("It may go on "+strs.Count(most-grants, "more time")+", each time for as "+
			"many rounds and replies as it took before it paused.", t)}, verb: "continue", use: resume}
}

// Row of a reply not over that no one need answer: what its member does now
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
	if started := render.Relative(timeOf(task.GetStarted())); started != "" {
		detail = append(detail, render.Dim("Started "+started, t))
	}
	return entry{key: "task:" + task.GetId(), group: groupNow, cells: []string{mark, words, render.Dim(since, t)}, detail: detail}
}

// Row of a member: its name and handle with the profile it answers as, of this computer or of the peer it is reached through, how the room
// reaches one of another icebath and what it does now, enter addressing it in the message box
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
	answers := member.GetProfile()
	detail := []string{called(member, t) + render.Dim(" · answers as the profile "+answers, t)}
	mark := render.Dim(t.Glyphs.Agent, t)
	if peer := member.GetPeer(); peer != "" || member.GetInstallation() != "" {
		answers = cmp.Or(member.GetPeerProfile(), "the server's own") + " of " + cmp.Or(peer, member.GetInstallation())
		detail = []string{called(member, t) + render.Dim(" · answers as "+answers, t)}
		if broken := linked(member); broken != "" {
			mark = render.Warm(t.Glyphs.Warn, t)
			detail = append(detail, render.Warm(label(member)+" "+broken+". "+strs.Full(member.GetLinkError()), t))
		}
	}
	if now != "" {
		detail = append(detail, now)
	}
	e := entry{key: "member:" + member.GetId(), group: groupMembers, cells: []string{mark, called(member, t), render.Dim(answers, t)},
		detail: detail}
	if r.live() {
		e.verb = "address"
		e.use = func() tea.Cmd { return tea.Batch(s.hub.Leave(), r.mention(member.GetHandle())) }
	}
	return e
}

// Row of a file of a message of the log: open on enter for a picture or text, save beside it, and for any other kind save on enter
func (s *sheet) file(kept logged) entry {
	t := s.r.d.kit.Env.Theme
	file := kept.file
	about := strings.Join(slices.DeleteFunc([]string{render.Bytes(file.GetSize()), kept.from, ago(kept.at)}, func(part string) bool {
		return part == ""
	}), " · ")
	detail := []string{render.Heading(file.GetName(), t), render.Dim(strings.Join(slices.DeleteFunc([]string{file.GetKind(), file.GetMime(),
		render.Bytes(file.GetSize())}, func(part string) bool { return part == "" }), " · "), t)}
	if kept.from != "" {
		detail = append(detail, render.Dim(strings.TrimSpace("Sent by "+kept.from+" "+render.Relative(timeOf(kept.at))), t))
	}
	save := func() tea.Cmd { return s.save(file) }
	e := entry{key: "file:" + file.GetId(), group: groupFiles, cells: []string{render.Warm(t.Glyphs.Attach, t), file.GetName(),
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

// Stops the work of the room after the question along the bottom of the page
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

// Stops the work of the room after the question asked along the bottom of the list, saying how many replies it stopped
func (d *desk) stop(hub *cards.Hub, on *cards.List, id, name string, then func() tea.Cmd) tea.Cmd {
	// One id for this stop, so a stop asked again after its answer was lost changes nothing more
	cancel := "stop:" + strs.Random(16)
	question := cards.Question{Text: "Stop the work in " + name + "? The reply under way and those waiting stop, and so does every " +
		"discussion started so far.", Verb: "Stop"}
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
	field := cards.Field{Label: "Name", Value: name, Select: true, Help: "What the room is called", Check: d.named}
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

// Lets the discussion that paused go on as long again
func (d *desk) resume(hub *cards.Hub, id, discussion string, then func() tea.Cmd) tea.Cmd {
	return act(d, hub, "Letting the discussion go on...", func(ctx context.Context) (*roomsv1.ContinueResponse, error) {
		return d.service.Continue(ctx, &roomsv1.ContinueRequest{Room: id, Discussion: discussion})
	}, func(*roomsv1.ContinueResponse) string { return "The discussion goes on." }, then)
}

// Answers the approval the reply of a member waits on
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

// Has a reply put off tried again, or the preparation of a room that stalled, as it stood when it was shown
func (d *desk) retry(hub *cards.Hub, id string, wait *roomsv1.Pending, who string, then func() tea.Cmd) tea.Cmd {
	said := "Trying the reply of " + who + " again."
	if wait.GetStatus() == stalled {
		said = "Trying again to give the members their replies."
	}
	request := &roomsv1.RetryRequest{Room: id, Task: wait.GetTask(), Generation: wait.GetGeneration(), Cancels: wait.GetCancels()}
	return act(d, hub, "Trying again...", func(ctx context.Context) (*roomsv1.RetryResponse, error) {
		return d.service.Retry(ctx, request)
	}, func(*roomsv1.RetryResponse) string { return said }, then)
}

// Lets go of a reply put off or one whose outcome is not known, after the question asked along the bottom of the list, so the discussion
// goes on without it
func (d *desk) discard(hub *cards.Hub, on *cards.List, id string, wait *roomsv1.Pending, who string, then func() tea.Cmd) tea.Cmd {
	request := &roomsv1.DiscardRequest{Room: id, Task: wait.GetTask(), Generation: wait.GetGeneration(), Cancels: wait.GetCancels()}
	on.Confirm(cards.Question{Text: "Discard the reply of " + who + "? The discussion goes on without it.", Verb: "Discard", Deletes: true},
		func() tea.Cmd {
			return act(d, hub, "Discarding...", func(ctx context.Context) (*roomsv1.DiscardResponse, error) {
				return d.service.Discard(ctx, request)
			}, func(*roomsv1.DiscardResponse) string { return "Discarded the reply of " + who + "." }, then)
		})
	return hub.PopTo(on)
}
