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
)

// Link status strings returned by the service for unreachable remote members
const (
	linkUnavailable = "unavailable"
	linkReauthorize = "reauthorize"
)

// queuedOp returns the label for a pending replica operation queued for the home server, or "" for an operation it does not know.
func queuedOp(op string) string {
	switch op {
	case "send":
		return "a message"
	case "rename":
		return "a rename"
	case "stop":
		return "a stop"
	case "continue":
		return "continuing the discussion"
	case "approve":
		return "an approval response"
	case "retry":
		return "a retry"
	case "discard":
		return "a discarded reply"
	case "disband":
		return "disbanding the room"
	case "fetch":
		return "a file download"
	case "configure":
		return "a settings change"
	case "members":
		return "a member change"
	}
	return ""
}

// Builds the sharing and host history rows for the room page.
func (s *sheet) sharing() []entry {
	r := s.r
	t := r.d.kit.Env.Theme
	g := t.Glyphs
	var entries []entry
	found := r.found
	if found.GetReplica() {
		home := cmp.Or(plain(found.GetHome()), plain(found.GetAuthority()))
		about := "Not synced yet"
		if since := ago(found.GetSynced()); since != "" {
			about = "Synced " + since + " ago"
		}
		if n := found.GetQueued(); n > 0 {
			about += " · " + strs.Count(int(n), "change") + " queued"
		}
		entries = append(entries, entry{key: "copy:home", group: groupSharing, cells: []string{render.Cool(g.Bullet, t),
			"Copy from " + home, render.Dim(about, t)}, detail: []string{"This icebath stores a synced copy of a room hosted by " + home +
			". Your actions are forwarded to " + home + " on the next sync, and " + home + " maintains the log.", render.Dim(about, t)},
			verb: "read", use: s.replica})
		if r.live() {
			entries = append(entries, entry{key: "copy:promote", group: groupSharing, cells: []string{render.Warm(g.Bullet, t),
				"Take over hosting here", render.Dim("Use if "+home+" is permanently gone", t)}, detail: []string{"Promotes this icebath to " +
				"host the room from its local copy, and " + home + " will stop hosting once notified.", render.Dim("Pending actions "+
				"queued for "+home+" will be applied here.", t)}, verb: "continue", use: s.promote})
		}
	}
	if found.GetHere() && !found.GetReplica() {
		for _, share := range found.GetShares() {
			entries = append(entries, s.share(share))
		}
		if r.live() {
			entries = append(entries, entry{key: "share:new", group: groupSharing, cells: []string{render.Dim(g.Bullet, t),
				"Share with a peer", render.Dim("Allow users on a peer to read and participate", t)}, detail: []string{"Keeps a replica " +
				"synced every second with a configured peer so its users can read and participate in the room."}, verb: "share",
				use: s.shareWith})
		}
	}
	entries = append(entries, entry{key: "work", group: groupSharing, cells: []string{render.Dim(g.Bullet, t), "Hosts and work",
		render.Dim("Epoch "+strconv.FormatInt(found.GetEpoch(), 10), t)}, detail: []string{"Room host history and the latest work " +
		"reported by each host."}, verb: "read", use: s.work})
	return entries
}

// Builds the row for an active room share with a peer.
func (s *sheet) share(share *roomsv1.Share) entry {
	r := s.r
	t := r.d.kit.Env.Theme
	g := t.Glyphs
	about := "Synced " + strs.Count(int(share.GetPushed()), "event")
	mark := render.Cool(g.Live, t)
	peer := plain(share.GetPeer())
	detail := []string{render.Heading(peer, t) + render.Dim(" · shared via profile "+plain(share.GetProfile()), t)}
	switch {
	case share.GetRemoving():
		about, mark = "Removing replica", render.Dim(g.Hollow, t)
		detail = append(detail, render.Dim("The peer will drop its copy on the next sync.", t))
	case share.GetError() != "":
		about, mark = "Sync error", render.Warm(g.Warn, t)
		detail = append(detail, render.Warm(strs.Full(plain(share.GetError())), t))
	}
	if when := strs.Relative(timeOf(share.GetSynced())); when != "" {
		detail = append(detail, render.Dim("Last synced "+when, t))
	}
	e := entry{key: "share:" + share.GetProfile() + ":" + share.GetPeer(), group: groupSharing, cells: []string{mark,
		"Shared with " + peer, render.Dim(about, t)}, detail: detail}
	if !share.GetRemoving() && r.live() {
		e.verb, e.use = "unshare", func() tea.Cmd { return s.unshare(share) }
	}
	return e
}

// Prompts to select a peer and shares the room with it.
func (s *sheet) shareWith() tea.Cmd {
	r := s.r
	hub := s.hub
	hub.Busy("Loading peers...")
	return tui.Call(hub, func() (*roomsv1.PeersResponse, error) {
		return r.d.service.Peers(r.d.kit.Env.Ctx, &roomsv1.PeersRequest{Room: r.id})
	}, func(known *roomsv1.PeersResponse) tea.Cmd {
		hub.Quiet()
		var choices []tui.Choice
		// Track peers without an auth key because room sync requires authentication
		keyless := map[string]bool{}
		for _, peer := range known.GetPeers() {
			if slices.ContainsFunc(known.GetShares(), func(share *roomsv1.Share) bool {
				return share.GetPeer() == peer.GetName() && !share.GetRemoving()
			}) {
				continue
			}
			keyless[peer.GetName()] = !peer.GetKeyed()
			detail := "icebath at " + plain(peer.GetUrl())
			if !peer.GetKeyed() {
				detail = "Missing peer key. Add a key with /peers set " + plain(peer.GetName()) + " --key."
			}
			choices = append(choices, tui.Choice{ID: peer.GetName(), Title: plain(peer.GetName()), Detail: detail, Group: "Peers",
				Verb: "Share"})
		}
		if len(choices) == 0 {
			if len(known.GetPeers()) == 0 {
				return hub.Fail("Cannot share room because this profile has no peers. Add a peer with /peers add.")
			}
			return hub.Fail("This room is already shared with every configured peer.")
		}
		name := r.Title()
		flow := r.d.kit.Flow(hub, "Share "+name)
		intro := "Share " + name + " with a peer. The peer will maintain a synced copy for its users."
		return flow.PickVerb(intro, choices, "", "Share", func(choice tui.Choice) tea.Cmd {
			if keyless[choice.ID] {
				return hub.Fail(choice.ID + " has no key configured and cannot sync. Add a key with /peers set " + choice.ID + " --key.")
			}
			return act(r.d, hub, "Sharing...", func(ctx context.Context) (*roomsv1.ShareResponse, error) {
				return r.d.service.Share(ctx, &roomsv1.ShareRequest{Room: r.id, Peer: choice.ID})
			}, func(*roomsv1.ShareResponse) string {
				return "Shared " + name + " with " + choice.ID + ". Sync begins within a second."
			}, func() tea.Cmd { return tea.Batch(flow.End(), r.load()) })
		})
	})
}

// Confirms and stops sharing the room with the given peer.
func (s *sheet) unshare(share *roomsv1.Share) tea.Cmd {
	r := s.r
	name, peer, shown := r.Title(), share.GetPeer(), plain(share.GetPeer())
	question := cards.Question{Text: "Stop sharing " + name + " with " + shown + "? Its copy will be removed on the next sync.", Verb: "Unshare",
		Deletes: true}
	s.list.Confirm(question, func() tea.Cmd {
		return act(r.d, s.hub, "Unsharing...", func(ctx context.Context) (*roomsv1.UnshareResponse, error) {
			return r.d.service.Unshare(ctx, &roomsv1.UnshareRequest{Room: r.id, Peer: peer, Profile: share.GetProfile()})
		}, func(*roomsv1.UnshareResponse) string {
			return "Stopped sharing " + name + " with " + shown + "."
		}, r.load)
	})
	return s.hub.PopTo(s.list)
}

// Prompts for a reason and confirmation, then promotes the local replica to host authority.
func (s *sheet) promote() tea.Cmd {
	r := s.r
	if !r.live() {
		return s.hub.Fail(r.shut())
	}
	name := r.Title()
	home := cmp.Or(plain(r.found.GetHome()), plain(r.found.GetAuthority()))
	field := cards.Field{Label: "Why", Help: "Recorded in the room log."}
	return r.d.kit.Ask(s.hub, "Take over hosting "+name, field, "Next", func(text string) tea.Cmd {
		reason := strings.TrimSpace(text)
		question := cards.Question{Text: "Take over hosting " + name + " here? This icebath becomes the primary host, and " + home +
			" will stop hosting once notified.", Verb: "Continue"}
		s.list.Confirm(question, func() tea.Cmd {
			return act(r.d, s.hub, "Promoting room...", func(ctx context.Context) (*roomsv1.PromoteResponse, error) {
				return r.d.service.Promote(ctx, &roomsv1.PromoteRequest{Room: r.id, Reason: reason})
			}, func(done *roomsv1.PromoteResponse) string {
				said := name + " is now hosted here."
				if n := done.GetApplied(); n > 0 {
					said += " Applied " + strs.Count(int(n), "queued change") + "."
				}
				if failed := done.GetFailed(); len(failed) > 0 {
					said += " " + strs.Count(len(failed), "queued change") + " failed: " + strings.Join(failed, "; ") + "."
				}
				return said
			}, r.load)
		})
		return s.hub.PopTo(s.list)
	})
}

// Opens a detail page showing replica sync status, queued mutations, and home host work evidence.
func (s *sheet) replica() tea.Cmd {
	r := s.r
	hub := s.hub
	hub.Busy("Loading replica details...")
	return tui.Call(hub, func() (*roomsv1.ReplicaStateResponse, error) {
		return r.d.service.ReplicaState(r.d.kit.Env.Ctx, &roomsv1.ReplicaStateRequest{Room: r.id})
	}, func(got *roomsv1.ReplicaStateResponse) tea.Cmd {
		hub.Quiet()
		lines := r.copyRows(got)
		page := cards.NewPage(r.d.kit.Env, cards.PageSpec{Title: "Copy of " + r.Title(), Key: "rooms.copy",
			Lines: func(int) []string { return lines }})
		return hub.Push(page)
	})
}

// Formats sanitized display lines for the replica status page.
func (r *room) copyRows(got *roomsv1.ReplicaStateResponse) []string {
	t := r.d.kit.Env.Theme
	field := func(name, value string) string { return render.Dim(name+": ", t) + value }
	authority := plain(got.GetAuthority())
	lines := append(append([]string{render.Heading("Copy of "+r.Title(), t)}, make([]string, space.Gap)...),
		field("Home", cmp.Or(plain(got.GetHome()), authority)+render.Dim(" "+authority, t)),
		field("URL", cmp.Or(plain(got.GetUrl()), "unknown")),
		field("Shared via", "profile "+plain(got.GetThrough())),
		field("Events", strs.Count(int(got.GetKept()), "event")+" of "+strs.Count(int(got.GetKnown()), "event")),
		field("Last synced", cmp.Or(strs.Relative(timeOf(got.GetSynced())), "never")))
	if queued := got.GetQueued(); len(queued) > 0 {
		lines = append(append(lines, make([]string, space.Gap)...), render.Heading("Queued for home", t))
		for _, op := range queued {
			what := cmp.Or(queuedOp(op.GetOp()), plain(op.GetOp()))
			line := strs.Sentence(what) + render.Dim(" · "+cmp.Or(ago(op.GetQueued()), "now"), t)
			if refused := plain(op.GetError()); refused != "" {
				line += " · " + render.Bad("refused: "+refused, t)
			}
			lines = append(lines, line)
		}
	}
	if work := got.GetWork(); work != nil {
		lines = append(lines, make([]string, space.Gap)...)
		lines = append(lines, r.evidence(work)...)
	}
	return lines
}

// Opens a detail page showing room host spans and reported work history.
func (s *sheet) work() tea.Cmd {
	r := s.r
	hub := s.hub
	hub.Busy("Loading host history...")
	return tui.Call(hub, func() (*roomsv1.WorkResponse, error) {
		return r.d.service.Work(r.d.kit.Env.Ctx, &roomsv1.WorkRequest{Room: r.id})
	}, func(got *roomsv1.WorkResponse) tea.Cmd {
		hub.Quiet()
		lines := r.hostRows(got)
		page := cards.NewPage(r.d.kit.Env, cards.PageSpec{Title: "Hosts of " + r.Title(), Key: "rooms.work",
			Lines: func(int) []string { return lines }})
		return hub.Push(page)
	})
}

// Formats sanitized display lines for the room host history page.
func (r *room) hostRows(got *roomsv1.WorkResponse) []string {
	t := r.d.kit.Env.Theme
	lines := []string{render.Heading("Hosts of "+r.Title(), t)}
	for _, span := range got.GetSpans() {
		from := "from start"
		if span.GetFrom() > 1 {
			from = "from event " + strconv.FormatInt(span.GetFrom(), 10)
		}
		lines = append(lines, plain(span.GetAuthority())+render.Dim(" · epoch "+strconv.FormatInt(span.GetEpoch(), 10)+" · "+from, t))
	}
	for _, record := range got.GetRecords() {
		lines = append(lines, make([]string, space.Gap)...)
		lines = append(lines, r.evidence(record)...)
	}
	if len(got.GetRecords()) == 0 {
		lines = append(append(lines, make([]string, space.Gap)...), render.Dim("No host work reports recorded yet.", t))
	}
	return lines
}

// Formats reported task and guest run evidence for a single host epoch.
func (r *room) evidence(record *roomsv1.Evidence) []string {
	t := r.d.kit.Env.Theme
	head := "Work by " + plain(record.GetAuthority()) + " (epoch " + strconv.FormatInt(record.GetEpoch(), 10) + ")"
	lines := []string{render.Heading(head, t)}
	told := "Captured " + cmp.Or(strs.Relative(timeOf(record.GetCaptured())), "at unknown time") + ", through event " +
		strconv.FormatInt(record.GetThrough(), 10)
	lines = append(lines, render.Dim(told, t))
	if partial := record.GetPartial(); partial != "" {
		lines = append(lines, render.Warm("Incomplete report: "+plainly(partial), t))
	}
	for _, task := range record.GetTasks() {
		line := doing(task.GetStatus(), r.who(task.GetMember()))
		if line == "" {
			line = r.who(task.GetMember()) + " " + plain(task.GetStatus())
		}
		if answers := plain(task.GetAnswers()); answers != "" {
			line += render.Dim(" · profile "+answers, t)
		}
		if task.GetGeneration() > 1 {
			line += render.Dim(" · attempt "+strconv.Itoa(int(task.GetGeneration())), t)
		}
		lines = append(lines, line)
	}
	for _, run := range record.GetRuns() {
		lines = append(lines, r.who(run.GetMember())+render.Dim(" runs on "+plain(run.GetInstallation())+" as "+plain(run.GetProfile())+
			", run "+plain(run.GetRun()), t))
	}
	if len(record.GetTasks()) == 0 && len(record.GetRuns()) == 0 && record.GetPartial() == "" {
		lines = append(lines, "No active replies.")
	}
	if record.GetStop() != "" {
		lines = append(lines, render.Dim("Stop requested at event "+strconv.FormatInt(record.GetStopSeq(), 10), t))
	}
	for _, limit := range record.GetLimits() {
		lines = append(lines, render.Dim(strs.Full(plain(limit)), t))
	}
	return lines
}

// Returns a short warning phrase for a broken remote member link, or empty string if healthy.
func linked(member *roomsv1.Member) string {
	switch member.GetLink() {
	case linkUnavailable:
		return "unreachable"
	case linkReauthorize:
		return "needs re-seating"
	}
	return ""
}
