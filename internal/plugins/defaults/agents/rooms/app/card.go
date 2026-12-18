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

// Section headings on the room page
const (
	groupWaiting = "Waiting on you"
	groupRoom    = "Room"
	groupNow     = "Now"
	groupMembers = "Members"
	groupSharing = "Sharing"
	groupFiles   = "Files"
)

// Ordered reply statuses and display labels for the page footer summary
var standings = []struct{ status, words string }{{queued, "waiting to answer"}, {running, "answering"}, {stopping, "being stopped"},
	{indeterminate, "unknown"}, {deferred, "deferred"}, {settled, "answered"}, {failed, "failed"}, {cancelled, "stopped"}}

// Overlay page displaying pending actions, room controls, active tasks, members, sharing status, and files.
type sheet struct {
	r    *room
	hub  *cards.Hub
	list *cards.List
	// Cached rows and theme ID from the last build
	entries []entry
	rows    [][]string
	look    theme.ID
}

// Single row item on the room page
type entry struct {
	key     string
	group   string
	cells   []string
	detail  []string
	verb    string
	use     func() tea.Cmd
	answers []answer
}

// Secondary keybinding action attached to a room page row
type answer struct {
	action string
	label  string
	do     func() tea.Cmd
}

// Opens the room page overlay, selecting the first row matching prefix at, and optionally running ask afterward.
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
		// Rebuild rows only when the theme changes or room state updates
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

// Returns row i, or nil if out of range.
func (s *sheet) at(i int) *entry {
	if i < 0 || i >= len(s.entries) {
		return nil
	}
	return &s.entries[i]
}

// Returns a handler that invokes the matching secondary action on the selected row.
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

// Rebuilds page rows and preserves selection by row key.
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

// Recomputes page rows, keeping the existing slice when theme and rendered content are unchanged.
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

// Reports whether two page entries render identically.
func alike(a, b entry) bool {
	return a.key == b.key && a.group == b.group && a.verb == b.verb && (a.use == nil) == (b.use == nil) && slices.Equal(a.cells, b.cells) &&
		slices.Equal(a.detail, b.detail) && slices.EqualFunc(a.answers, b.answers, func(x, y answer) bool {
		return x.action == y.action && x.label == y.label
	})
}

// Renders the single-line header above the room page list.
func (s *sheet) intro() []string {
	r := s.r
	t := r.d.kit.Env.Theme
	return []string{render.Heading(r.Title(), t) + apart() + render.Dim(plain(r.id), t)}
}

// Formats the page footer summarizing room status and reply counts.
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

// Returns footer key hints for the selected row and active room controls.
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

// Constructs all rows for the room page.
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
			entries = append(entries, does("detach", "Drop attached files", "Remove "+strs.Count(len(r.attached), "file")+
				" from the next message", "drop", func() tea.Cmd {
				return tea.Batch(r.detach(), s.hub.Leave())
			}))
		}
	}
	if len(r.events) > 0 && r.events[0].GetSeq() > 1 {
		entries = append(entries, does("earlier", "Load earlier messages", "Load older log events, "+
			strconv.Itoa(logPage)+" at a time", "read", r.earlier))
	}
	if r.live() {
		entries = append(entries,
			does("rename", "Rename", "Change the room name", "rename", s.rename),
			does("stop", "Stop work", "Stop active replies, queued replies, and open discussions", "stop", s.stop),
			does("disband", "Disband", "Stop all work permanently; the log stays readable temporarily",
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

// Builds the row for a member's pending approval request.
func (s *sheet) approval(ask *roomsv1.Approval) entry {
	r := s.r
	t := r.d.kit.Env.Theme
	who := r.who(ask.GetMember())
	what := asked(who, ask)
	field := func(name, value string) string { return render.Dim(name+": ", t) + value }
	detail := []string{render.Warm(what, t)}
	// Render the command in full with preserved line breaks below the summary fields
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
		e.detail = append(detail, render.Dim("You answered "+plain(choice)+". The reply will apply it next.", t))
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

// Builds the row for a deferred, indeterminate, or stalled pending item with retry/discard actions.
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

// Builds the row for a paused discussion with a Continue action until the limit is reached.
func (s *sheet) paused(pause *roomsv1.Pause) entry {
	r := s.r
	t := r.d.kit.Env.Theme
	most, grants := int(pause.GetMost()), int(pause.GetGrants())
	if grants >= most {
		what := "The discussion paused and reached its continue limit"
		return entry{key: "wait:pause", group: groupWaiting, cells: []string{render.Warm(t.Glyphs.Warn, t), what, ""},
			detail: []string{render.Warm(what+".", t), render.Dim("Send a new message to start another discussion.", t)}}
	}
	what := "The discussion paused. Use Continue to resume it."
	left := strconv.Itoa(most-grants) + " of " + strconv.Itoa(most) + " left"
	resume := func() tea.Cmd { return r.resume(s.hub) }
	return entry{key: "wait:pause", group: groupWaiting, cells: []string{render.Warm(t.Glyphs.Warn, t), what, render.Dim(left, t)},
		detail: []string{render.Warm(what, t), render.Dim("Can continue "+strs.Count(most-grants, "more time")+", each with the "+
			"same round and reply limits.", t)}, verb: "continue", use: resume}
}

// Builds the row for an active or queued member reply.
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
		detail = append(detail, render.Dim("Attempt "+strconv.Itoa(int(task.GetGeneration()))+".", t))
	}
	if started := strs.Relative(timeOf(task.GetStarted())); started != "" {
		detail = append(detail, render.Dim("Started "+started, t))
	}
	return entry{key: "task:" + task.GetId(), group: groupNow, cells: []string{mark, words, render.Dim(since, t)}, detail: detail}
}

// Builds the row for a room member, including peer link warnings and an action to insert @handle in the composer.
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
	detail := []string{called(member, t) + render.Dim(" · profile "+answers, t)}
	mark := render.Dim(t.Glyphs.Agent, t)
	if peer := member.GetPeer(); peer != "" || member.GetInstallation() != "" {
		answers = cmp.Or(plain(member.GetPeerProfile()), "default profile") + " on " + cmp.Or(plain(peer), plain(member.GetInstallation()))
		detail = []string{called(member, t) + render.Dim(" · "+answers, t)}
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

// Builds the row for a file attachment in the loaded room log.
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

// Prompts for a new room name.
func (s *sheet) rename() tea.Cmd {
	r := s.r
	if !r.live() {
		return s.hub.Fail(r.shut())
	}
	return r.d.rename(s.hub, r.id, r.Title(), r.load)
}

// Confirms and stops all active work in the room.
func (s *sheet) stop() tea.Cmd {
	r := s.r
	if !r.live() {
		return s.hub.Fail(r.shut())
	}
	return r.d.stop(s.hub, s.list, r.id, r.Title(), r.load)
}

// Confirms and disbands the room permanently.
func (s *sheet) disband() tea.Cmd {
	r := s.r
	if !r.live() {
		return s.hub.Fail(r.shut())
	}
	return r.d.disband(s.hub, s.list, r.id, r.Title(), r.load)
}

// Prompts for confirmation and stops active work in the room.
func (d *desk) stop(hub *cards.Hub, on *cards.List, id, name string, then func() tea.Cmd) tea.Cmd {
	// Reuse a single idempotency key per confirmation prompt
	cancel := "stop:" + strs.Random(16)
	question := cards.Question{Text: "Stop work in " + name + "? Active replies, queued replies, and open discussions will stop.",
		Verb: "Stop"}
	on.Confirm(question, func() tea.Cmd {
		return act(d, hub, "Stopping work...", func(ctx context.Context) (*roomsv1.StopResponse, error) {
			return d.service.Stop(ctx, &roomsv1.StopRequest{Room: id, Id: cancel})
		}, func(stopped *roomsv1.StopResponse) string {
			return stoppedWith("Stopped work in "+name+".", stopped.GetStopped())
		}, then)
	})
	return hub.PopTo(on)
}

// Prompts for confirmation and disbands the room permanently.
func (d *desk) disband(hub *cards.Hub, on *cards.List, id, name string, then func() tea.Cmd) tea.Cmd {
	on.Confirm(cards.Question{Text: "Disband " + name + " permanently?", Verb: "Disband", Deletes: true}, func() tea.Cmd {
		return act(d, hub, "Disbanding...", func(ctx context.Context) (*roomsv1.DisbandResponse, error) {
			return d.service.Disband(ctx, &roomsv1.DisbandRequest{Room: id})
		}, func(gone *roomsv1.DisbandResponse) string {
			switch {
			case gone.GetExpired():
				return logGone
			case gone.GetExisted():
				return name + " was already disbanded."
			}
			return stoppedWith("Disbanded "+name+".", gone.GetStopped())
		}, then)
	})
	return hub.PopTo(on)
}

// Prompts for a new room name and sends an idempotent rename request.
func (d *desk) rename(hub *cards.Hub, id, name string, then func() tea.Cmd) tea.Cmd {
	// Reuse a single idempotency key per rename prompt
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

// Resumes a paused discussion with another batch of rounds and replies.
func (d *desk) resume(hub *cards.Hub, id, discussion string, then func() tea.Cmd) tea.Cmd {
	return act(d, hub, "Resuming discussion...", func(ctx context.Context) (*roomsv1.ContinueResponse, error) {
		return d.service.Continue(ctx, &roomsv1.ContinueRequest{Room: id, Discussion: discussion})
	}, func(*roomsv1.ContinueResponse) string { return "Discussion resumed." }, then)
}

// Submits a member approval decision.
func (d *desk) answer(hub *cards.Hub, id string, ask *roomsv1.Approval, choice, who string, then func() tea.Cmd) tea.Cmd {
	request := &roomsv1.ApproveRequest{Room: id, Member: ask.GetMember(), Task: ask.GetTask(), Generation: ask.GetGeneration(),
		Request: ask.GetRequest(), Choice: choice}
	said := "Approved once for " + who + "."
	if choice == deny {
		said = "Denied for " + who + "."
	}
	return act(d, hub, "Answering "+who+"...", func(ctx context.Context) (*roomsv1.ApproveResponse, error) {
		return d.service.Approve(ctx, request)
	}, func(*roomsv1.ApproveResponse) string { return said }, then)
}

// Retries a deferred reply or stalled room preparation.
func (d *desk) retry(hub *cards.Hub, id string, wait *roomsv1.Pending, who string, then func() tea.Cmd) tea.Cmd {
	said := "Retrying reply from " + who + "."
	if wait.GetStatus() == stalled {
		said = "Retrying member reply dispatch."
	}
	request := &roomsv1.RetryRequest{Room: id, Task: wait.GetTask(), Generation: wait.GetGeneration(), Cancels: wait.GetCancels()}
	return act(d, hub, "Retrying...", func(ctx context.Context) (*roomsv1.RetryResponse, error) {
		return d.service.Retry(ctx, request)
	}, func(*roomsv1.RetryResponse) string { return said }, then)
}

// Confirms and discards a pending reply so the discussion continues without it.
func (d *desk) discard(hub *cards.Hub, on *cards.List, id string, wait *roomsv1.Pending, who string, then func() tea.Cmd) tea.Cmd {
	request := &roomsv1.DiscardRequest{Room: id, Task: wait.GetTask(), Generation: wait.GetGeneration(), Cancels: wait.GetCancels()}
	on.Confirm(cards.Question{Text: "Discard reply from " + who + "? The discussion will continue without it.", Verb: "Discard", Deletes: true},
		func() tea.Cmd {
			return act(d, hub, "Discarding...", func(ctx context.Context) (*roomsv1.DiscardResponse, error) {
				return d.service.Discard(ctx, request)
			}, func(*roomsv1.DiscardResponse) string { return "Discarded reply from " + who + "." }, then)
		})
	return hub.PopTo(on)
}
