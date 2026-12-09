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

// Link states the service sends for a member on another icebath that the room cannot reach
const (
	linkUnavailable = "unavailable"
	linkReauthorize = "reauthorize"
)

// Plain words for the change kinds queued on a copy for its home, keyed by the service operation name
var queuedOps = map[string]string{"send": "a message", "rename": "a new name", "stop": "a stop", "continue": "continuing the discussion",
	"approve": "an answer to an approval", "retry": "a retry", "discard": "a discarded reply", "disband": "disbanding it",
	"fetch": "a file asked for"}

// Builds the sharing rows. For a room hosted here: a row for each peer that has the room, which enter unshares, and while the room is
// live a row to share with another peer. For a copy of a room on another icebath: its home and sync state, and while the room is live a
// row to continue the room here. Then a row for the room hosts and their work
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
			"A copy from " + home, render.Dim(about, t)}, detail: []string{"This icebath has a copy of a room hosted by " + home +
			". Your actions are sent to " + home + " at the next sync, and " + home + " writes the log.", render.Dim(about, t)},
			verb: "read", use: s.replica})
		if r.live() {
			entries = append(entries, entry{key: "copy:promote", group: groupSharing, cells: []string{render.Warm(g.Bullet, t),
				"Continue the room here", render.Dim("For when "+home+" is gone for good", t)}, detail: []string{"This icebath becomes the " +
				"room's host, starting from its copy, and " + home + " stops hosting when it finds out.", render.Dim("Changes "+
				"queued for "+home+" are applied here, as you.", t)}, verb: "continue", use: s.promote})
		}
	}
	if found.GetHere() && !found.GetReplica() {
		for _, share := range found.GetShares() {
			entries = append(entries, s.share(share))
		}
		if r.live() {
			entries = append(entries, entry{key: "share:new", group: groupSharing, cells: []string{render.Dim(g.Bullet, t),
				"Share with a peer", render.Dim("Its users can read the room and act in it", t)}, detail: []string{"One of this profile's peers " +
				"keeps a copy of the room, synced every second, and its users' actions are sent back here."}, verb: "share",
				use: s.shareWith})
		}
	}
	entries = append(entries, entry{key: "work", group: groupSharing, cells: []string{render.Dim(g.Bullet, t), "Hosts and their work",
		render.Dim("Epoch "+strconv.FormatInt(found.GetEpoch(), 10), t)}, detail: []string{"The room's hosts since it was created, with " +
		"each host's last reported work."}, verb: "read", use: s.work})
	return entries
}

// Builds the row for a peer that has the room: the state of its last sync, and unshare on enter
func (s *sheet) share(share *roomsv1.Share) entry {
	r := s.r
	t := r.d.kit.Env.Theme
	g := t.Glyphs
	about := "Keeps " + strs.Count(int(share.GetPushed()), "event")
	mark := render.Cool(g.Live, t)
	peer := plain(share.GetPeer())
	detail := []string{render.Heading(peer, t) + render.Dim(" · shared by the profile "+plain(share.GetProfile()), t)}
	switch {
	case share.GetRemoving():
		about, mark = "Dropping its copy", render.Dim(g.Hollow, t)
		detail = append(detail, render.Dim("The peer drops its copy at the next sync, and the share goes with it.", t))
	case share.GetError() != "":
		about, mark = "Not synced", render.Warm(g.Warn, t)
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

// Asks the user to pick a profile peer that does not have the room yet, then shares the room with that peer
func (s *sheet) shareWith() tea.Cmd {
	r := s.r
	hub := s.hub
	hub.Busy("Reading the peers...")
	return tui.Call(hub, func() (*roomsv1.PeersResponse, error) {
		return r.d.service.Peers(r.d.kit.Env.Ctx, &roomsv1.PeersRequest{Room: r.id})
	}, func(known *roomsv1.PeersResponse) tea.Cmd {
		hub.Quiet()
		var choices []tui.Choice
		// Peers without a key, since a room cannot sync with such a peer
		keyless := map[string]bool{}
		for _, peer := range known.GetPeers() {
			if slices.ContainsFunc(known.GetShares(), func(share *roomsv1.Share) bool {
				return share.GetPeer() == peer.GetName() && !share.GetRemoving()
			}) {
				continue
			}
			keyless[peer.GetName()] = !peer.GetKeyed()
			detail := "The icebath at " + plain(peer.GetUrl())
			if !peer.GetKeyed() {
				detail = "Has no key, so the room can't sync with it. Add a key with /peers set " + plain(peer.GetName()) + " --key."
			}
			choices = append(choices, tui.Choice{ID: peer.GetName(), Title: plain(peer.GetName()), Detail: detail, Group: "Peers",
				Verb: "Share"})
		}
		if len(choices) == 0 {
			if len(known.GetPeers()) == 0 {
				return hub.Fail("The room was not shared because this profile has no peers. Add a peer with /peers add.")
			}
			return hub.Fail("The room is already shared with every peer in this profile.")
		}
		name := r.Title()
		flow := r.d.kit.Flow(hub, "Share "+name)
		intro := "Share " + name + " with one of this profile's peers. The peer keeps a copy for its users."
		return flow.PickVerb(intro, choices, "", "Share", func(choice tui.Choice) tea.Cmd {
			if keyless[choice.ID] {
				return hub.Fail(choice.ID + " has no key, so the room can't sync with it. Add a key with /peers set " + choice.ID + " --key.")
			}
			return act(r.d, hub, "Sharing...", func(ctx context.Context) (*roomsv1.ShareResponse, error) {
				return r.d.service.Share(ctx, &roomsv1.ShareRequest{Room: r.id, Peer: choice.ID})
			}, func(*roomsv1.ShareResponse) string {
				return "Shared " + name + " with " + choice.ID + ". It syncs within a second."
			}, func() tea.Cmd { return tea.Batch(flow.End(), r.load()) })
		})
	})
}

// Stops sharing the room with the peer after the question along the bottom of the page
func (s *sheet) unshare(share *roomsv1.Share) tea.Cmd {
	r := s.r
	name, peer, shown := r.Title(), share.GetPeer(), plain(share.GetPeer())
	question := cards.Question{Text: "Stop sharing " + name + " with " + shown + "? It drops its copy at the next sync.", Verb: "Unshare",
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

// Continues the copy here after asking why, which the log keeps, and a question along the bottom of the page
func (s *sheet) promote() tea.Cmd {
	r := s.r
	if !r.live() {
		return s.hub.Fail(r.shut())
	}
	name := r.Title()
	home := cmp.Or(plain(r.found.GetHome()), plain(r.found.GetAuthority()))
	field := cards.Field{Label: "Why", Help: "The room's log keeps it."}
	return r.d.kit.Ask(s.hub, "Continue "+name+" here", field, "Next", func(text string) tea.Cmd {
		reason := strings.TrimSpace(text)
		question := cards.Question{Text: "Continue " + name + " here? This icebath becomes its host, and " + home + " stops hosting " +
			"when it finds out.", Verb: "Continue"}
		s.list.Confirm(question, func() tea.Cmd {
			return act(r.d, s.hub, "Continuing the room here...", func(ctx context.Context) (*roomsv1.PromoteResponse, error) {
				return r.d.service.Promote(ctx, &roomsv1.PromoteRequest{Room: r.id, Reason: reason})
			}, func(done *roomsv1.PromoteResponse) string {
				said := name + " is hosted here from now on."
				if n := done.GetApplied(); n > 0 {
					said += " " + strs.Count(int(n), "queued change") + " made here."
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

// replica opens a page about the copy: its home and its address, its saved events, the changes queued for the home and the home's last
// reported work in the room.
func (s *sheet) replica() tea.Cmd {
	r := s.r
	hub := s.hub
	hub.Busy("Reading the copy...")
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

// copyRows returns the lines of the page about the copy: its home and its address, its saved events, the changes queued for the home and
// the home's last reported work in the room. The home and its peer told every name and reason in them, so each is made safe to draw.
func (r *room) copyRows(got *roomsv1.ReplicaStateResponse) []string {
	t := r.d.kit.Env.Theme
	field := func(name, value string) string { return render.Dim(name+": ", t) + value }
	authority := plain(got.GetAuthority())
	lines := append(append([]string{render.Heading("A copy of "+r.Title(), t)}, make([]string, space.Gap)...),
		field("Home", cmp.Or(plain(got.GetHome()), authority)+render.Dim(" "+authority, t)),
		field("Reached at", cmp.Or(plain(got.GetUrl()), "an address not told yet")),
		field("Shared through", "the profile "+plain(got.GetThrough())),
		field("Kept", strs.Count(int(got.GetKept()), "event")+" of "+strs.Count(int(got.GetKnown()), "event")),
		field("Synced", cmp.Or(strs.Relative(timeOf(got.GetSynced())), "never")))
	if queued := got.GetQueued(); len(queued) > 0 {
		lines = append(append(lines, make([]string, space.Gap)...), render.Heading("Queued for the home", t))
		for _, op := range queued {
			what := cmp.Or(queuedOps[op.GetOp()], plain(op.GetOp()))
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

// work opens a page with the room's hosts from its start and each host's last reported work in the room, the current host first.
func (s *sheet) work() tea.Cmd {
	r := s.r
	hub := s.hub
	hub.Busy("Reading the hosts of the room...")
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

// hostRows returns the lines of the page with the room's hosts from its start and each host's last reported work in the room, the
// current host first. Each host name is made safe to draw, since another icebath can host the room.
func (r *room) hostRows(got *roomsv1.WorkResponse) []string {
	t := r.d.kit.Env.Theme
	lines := []string{render.Heading("Hosts of "+r.Title(), t)}
	for _, span := range got.GetSpans() {
		from := "from its start"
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
		lines = append(append(lines, make([]string, space.Gap)...), render.Dim("No host told what it was doing in the room yet.", t))
	}
	return lines
}

// Describes the work a host reported in the room for one epoch: the unfinished replies and the profile answering each, the member runs on
// other icebaths, the last stop request and notes on what the record does not cover
func (r *room) evidence(record *roomsv1.Evidence) []string {
	t := r.d.kit.Env.Theme
	head := "Work by " + plain(record.GetAuthority()) + " at epoch " + strconv.FormatInt(record.GetEpoch(), 10)
	lines := []string{render.Heading(head, t)}
	told := "Told " + cmp.Or(strs.Relative(timeOf(record.GetCaptured())), "at no known time") + ", through event " +
		strconv.FormatInt(record.GetThrough(), 10)
	lines = append(lines, render.Dim(told, t))
	if partial := record.GetPartial(); partial != "" {
		lines = append(lines, render.Warm("It does not tell the work whole: "+plainly(partial), t))
	}
	for _, task := range record.GetTasks() {
		line := doing(task.GetStatus(), r.who(task.GetMember()))
		if line == "" {
			line = r.who(task.GetMember()) + " " + plain(task.GetStatus())
		}
		if answers := plain(task.GetAnswers()); answers != "" {
			line += render.Dim(" · answers as "+answers, t)
		}
		if task.GetGeneration() > 1 {
			line += render.Dim(" · the "+strs.Place(int(task.GetGeneration()))+" try", t)
		}
		lines = append(lines, line)
	}
	for _, run := range record.GetRuns() {
		lines = append(lines, r.who(run.GetMember())+render.Dim(" runs at "+plain(run.GetInstallation())+" as "+plain(run.GetProfile())+
			", run "+plain(run.GetRun()), t))
	}
	if len(record.GetTasks()) == 0 && len(record.GetRuns()) == 0 && record.GetPartial() == "" {
		lines = append(lines, "No reply was in progress.")
	}
	if record.GetStop() != "" {
		lines = append(lines, render.Dim("Asked to stop at event "+strconv.FormatInt(record.GetStopSeq(), 10), t))
	}
	for _, limit := range record.GetLimits() {
		lines = append(lines, render.Dim(strs.Full(plain(limit)), t))
	}
	return lines
}

// Link problem words for a member on another icebath, empty when the room reaches the member
func linked(member *roomsv1.Member) string {
	switch member.GetLink() {
	case linkUnavailable:
		return "can't be reached"
	case linkReauthorize:
		return "has to be seated again"
	}
	return ""
}
