package app

import (
	"cmp"
	"regexp"
	"strconv"
	"strings"
	"sync"

	roomsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Room log event kind values returned by the service
const (
	kindMessage      = "message.user"
	kindReply        = "message.member"
	kindStart        = "turn.started"
	kindSettlement   = "turn.settled"
	kindFailure      = "turn.failed"
	kindCancellation = "turn.cancelled"
	kindDeferral     = "turn.deferred"
	kindCreation     = "room.created"
	kindRenaming     = "room.renamed"
	kindDisbanding   = "room.disbanded"
	kindSettings     = "room.context_set"
	kindMembers      = "room.members_changed"
	kindRouted       = "room.routed"
	kindAssignment   = "room.assignment"
	kindTools        = "turn.tools"
	kindHalt         = "room.stop_requested"
	kindActivity     = "room.activity"
	kindContinuation = "room.continued"
	kindOutage       = "member.unavailable"
	kindClaim        = "authority.claimed"
	kindLoss         = "authority.lost"
)

// Activity status when a discussion pauses at its round or reply limit
const restBounded = "bounded"

// Actor ID used on messages sent by the local user
const localActor = "local"

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Matches @handle mentions in message text
var mentionShape = lazyRegexp(`(?i)@([A-Za-z0-9][A-Za-z0-9._:-]*)`)

// reasons returns the human-readable description matching a room policy or runtime reason code, and reports false when the code is unknown.
func reasons(code string) (string, bool) {
	switch code {
	case "max_messages":
		return "reached reply limit", true
	case "max_rounds":
		return "reached round limit", true
	case "silent_round":
		return "a round passed with no reply", true
	case "superseded_by_newer_message":
		return "superseded by a newer message", true
	case "member_unavailable":
		return "member was unavailable", true
	case "member_unreachable":
		return "member could not be reached", true
	case "member_unseated":
		return "member could not be re-seated", true
	case "outcome_unknown":
		return "outcome is unknown", true
	case "run_cut_off":
		return "run was interrupted repeatedly", true
	case "turn_deadline_exceeded":
		return "timed out", true
	case "prepare_failed":
		return "room preparation failed", true
	}
	return "", false
}

// Matches snake_case reason codes
var codeShape = lazyRegexp(`^[a-z0-9]+(?:_[a-z0-9]+)*$`)

// Formats a service reason code or free-text reason into a single plain-text line.
func plainly(reason string) string {
	reason = strings.TrimSpace(reason)
	if words, known := reasons(reason); known {
		return words
	}
	if codeShape().MatchString(reason) {
		return strings.ReplaceAll(reason, "_", " ")
	}
	return plain(reason)
}

// Returns the current room member matching id, or nil if absent.
func (r *room) member(id string) *roomsv1.Member {
	for _, member := range r.found.GetMembers() {
		if member.GetId() == id {
			return member
		}
	}
	return nil
}

// Returns the display label for member id, checking current members and historical membership events before falling back to id.
func (r *room) who(id string) string {
	if member := r.member(id); member != nil {
		return cmp.Or(label(member), plain(id))
	}
	for i := len(r.events) - 1; i >= 0; i-- {
		changed := r.events[i].GetMembership()
		for _, roster := range [][]*roomsv1.Member{changed.GetMembers(), changed.GetPrevious()} {
			for _, seat := range roster {
				if seat.GetId() == id {
					return cmp.Or(label(seat), plain(id))
				}
			}
		}
	}
	return plain(id)
}

// Returns the sender label for a message actor, or empty string for the local user (rendered as "You").
func sender(actor *roomsv1.Actor) string {
	if actor.GetId() == localActor || actor.GetId() == "" {
		return ""
	}
	return cmp.Or(plain(actor.GetName()), plain(actor.GetId()))
}

// Returns a short status phrase for an in-progress, stopped, deferred, or unknown-outcome reply.
func doing(status, who string) string {
	switch status {
	case queued:
		return who + " is waiting to answer"
	case running:
		return who + " is answering"
	case stopping:
		return who + " is being stopped"
	case indeterminate:
		return "It is unknown whether " + who + " answered"
	case deferred:
		return who + " will answer later"
	}
	return ""
}

// Formats a member's approval prompt summary.
func asked(who string, ask *roomsv1.Approval) string {
	if command := plain(ask.GetCommand()); command != "" {
		return who + " asks to run " + command
	}
	if title := plain(ask.GetTitle()); title != "" {
		return who + " asks: " + title
	}
	return who + " asks for your approval: " + plain(ask.GetReason())
}

// Formats a pending reply or room preparation stall description.
func waited(who string, wait *roomsv1.Pending, why string) string {
	switch wait.GetStatus() {
	case stalled:
		return "Could not dispatch member replies: " + plain(cmp.Or(why, wait.GetReason()))
	case indeterminate:
		return doing(indeterminate, who)
	}
	if reason := plainly(wait.GetReason()); reason != "" {
		return doing(deferred, who) + ": " + reason
	}
	return doing(deferred, who)
}

// Renders a single log event wrapped to width w, returning nil for events with no visible log line.
func (r *room) said(e *roomsv1.Event, w int) []string {
	t := r.d.kit.Env.Theme
	note := func(text string, paint func(string, theme.Theme) string) []string {
		return markRows("", text, w, func(part string) string { return paint(part, t) })
	}
	switch e.GetKind() {
	case kindMessage:
		message := e.GetMessage()
		return r.message(render.Heading(cmp.Or(sender(e.GetActor()), "You"), t), e, message.GetText(), message.GetFiles(), nil, w)
	case kindReply:
		reply := e.GetReply()
		id := cmp.Or(reply.GetCoordinates().GetMember(), e.GetActor().GetId())
		name := cmp.Or(label(r.member(id)), plain(e.GetActor().GetName()), plain(id))
		head := render.Heading(name, t)
		if handle := plain(r.member(id).GetHandle()); handle != "" && handle != name {
			head += render.Dim(" @"+handle, t)
		}
		return r.message(head, e, reply.GetText(), reply.GetFiles(), reply.GetTo(), w)
	case kindStart:
		start := e.GetStart()
		who := r.who(start.GetCoordinates().GetMember())
		if start.GetGeneration() > 1 {
			return note(who+" restarted answering (attempt "+strconv.Itoa(int(start.GetGeneration()))+")", render.Dim)
		}
		return note(who+" started answering", render.Dim)
	case kindSettlement:
		if settlement := e.GetSettlement(); settlement.GetPassed() {
			return note(r.who(settlement.GetCoordinates().GetMember())+" passed", render.Dim)
		}
		return nil
	case kindFailure:
		failure := e.GetFailure()
		text := r.who(failure.GetCoordinates().GetMember()) + " failed to answer"
		if why := cmp.Or(plain(failure.GetError()), plainly(failure.GetReason())); why != "" {
			text += ": " + why
		}
		return note(text, render.Bad)
	case kindCancellation:
		cancellation := e.GetCancellation()
		text := r.who(cancellation.GetCoordinates().GetMember()) + " was stopped"
		if why, known := reasons(cancellation.GetReason()); known {
			text += ": " + why
		}
		return note(text, render.Dim)
	case kindDeferral:
		deferral := e.GetDeferral()
		text := doing(deferred, r.who(deferral.GetCoordinates().GetMember()))
		if why := plainly(deferral.GetReason()); why != "" {
			text += ": " + why
		}
		return note(text, render.Warm)
	case kindCreation:
		creation := e.GetCreation()
		names := make([]string, len(creation.GetMembers()))
		for i, member := range creation.GetMembers() {
			names[i] = r.who(member)
		}
		return note(cmp.Or(plain(creation.GetName()), r.Title())+" was created with "+strs.And(names), render.Dim)
	case kindRenaming:
		return note("Renamed to "+plain(e.GetRenaming().GetName()), render.Dim)
	case kindDisbanding:
		return note("Disbanded permanently", render.Dim)
	case kindSettings:
		settings := e.GetSettings()
		routing := "every member answers each message"
		switch settings.GetRouting() {
		case "lead":
			routing = "lead " + r.who(settings.GetLead()) + " routes each message"
		case "auto":
			routing = "the room selects who answers each message"
		}
		purpose := "no purpose set"
		if text := plain(settings.GetPurpose()); text != "" {
			purpose = "purpose \"" + text + "\""
		}
		text := "Room settings updated: " + strs.And([]string{routing, purpose})
		if notes := plain(settings.GetNotes()); notes != "" {
			return note(text+". Notes: "+notes, render.Dim)
		}
		return note(text+". No notes set", render.Dim)
	case kindMembers:
		changed := e.GetMembership()
		before, after := map[string]bool{}, map[string]bool{}
		for _, seat := range changed.GetPrevious() {
			before[seat.GetId()] = true
		}
		var joined, left, seats []string
		for _, seat := range changed.GetMembers() {
			after[seat.GetId()] = true
			seats = append(seats, cmp.Or(label(seat), plain(seat.GetId())))
			if !before[seat.GetId()] {
				joined = append(joined, cmp.Or(label(seat), plain(seat.GetId())))
			}
		}
		for _, seat := range changed.GetPrevious() {
			if !after[seat.GetId()] {
				left = append(left, cmp.Or(label(seat), plain(seat.GetId())))
			}
		}
		var changes []string
		if len(joined) > 0 {
			changes = append(changes, strs.And(joined)+" joined")
		}
		if len(left) > 0 {
			changes = append(changes, strs.And(left)+" left")
		}
		if len(changes) == 0 {
			return note("Members reordered: "+strs.And(seats), render.Dim)
		}
		return note("Members updated: "+strs.And(changes), render.Dim)
	case kindRouted:
		routed := e.GetRouted()
		switch {
		case routed.GetFallback():
			return note("Routing fallback: every member will answer", render.Dim)
		case routed.GetEveryone():
			return note("Routed to every member", render.Dim)
		}
		names := make([]string, len(routed.GetMembers()))
		for i, id := range routed.GetMembers() {
			names[i] = r.who(id)
		}
		return note("Routed to "+strs.And(names), render.Dim)
	case kindAssignment:
		assignment := e.GetAssignment()
		lead := r.who(assignment.GetLead())
		if assignment.GetFallback() {
			return note("Lead "+lead+" is answering directly", render.Dim)
		}
		names := make([]string, len(assignment.GetMembers()))
		for i, id := range assignment.GetMembers() {
			names[i] = r.who(id)
		}
		return note("Lead "+lead+" assigned the message to "+strs.And(names), render.Dim)
	case kindTools:
		used := e.GetTools()
		calls := make([]string, 0, len(used.GetTools())+1)
		for _, use := range used.GetTools() {
			call := use.GetName()
			if use.GetFailed() {
				call += " (failed)"
			}
			calls = append(calls, call)
		}
		if more := int(used.GetOmitted()); more > 0 {
			calls = append(calls, strs.Count(more, "more tool call"))
		}
		return note(r.who(used.GetMember())+" used "+strs.And(calls), render.Dim)
	case kindHalt:
		return note("Work in the room was stopped", render.Dim)
	case kindActivity:
		if activity := e.GetActivity(); activity.GetStatus() == restBounded {
			text := "Discussion paused"
			if why := plainly(activity.GetReason()); why != "" {
				text += ": " + why
			}
			return note(text, render.Warm)
		}
		return nil
	case kindContinuation:
		text := "Discussion continued"
		if grant := int(e.GetContinuation().GetGrant()); grant > 0 {
			text += " (" + strconv.Itoa(grant)
			if most := r.most(); most > 0 {
				text += " of " + strconv.Itoa(most)
			}
			text += ")"
		}
		return note(text, render.Dim)
	case kindOutage:
		outage := e.GetOutage()
		text := "Could not dispatch member replies"
		if why := cmp.Or(plain(outage.GetError()), plainly(outage.GetReason())); why != "" {
			text += ": " + why
		}
		return note(text, render.Bad)
	case kindClaim:
		claim := e.GetClaim()
		authority, previous := plain(claim.GetAuthority()), plain(claim.GetPrevious())
		text := "Room host transferred from " + previous + " to " + authority
		if claim.GetPromoted() {
			text = "Room promoted to host " + authority + " from saved replica because " + previous + " stopped hosting"
		}
		if why := plain(claim.GetReason()); why != "" {
			text += ": " + why
		}
		return note(text, render.Warm)
	case kindLoss:
		loss := e.GetLoss()
		return note(plain(loss.GetAuthority())+" took over hosting from "+plain(loss.GetPrevious()), render.Warm)
	}
	return nil
}

// Renders a user message or member reply with header, markdown body, and attached files indented at space.Lead.
func (r *room) message(head string, e *roomsv1.Event, text string, files []*roomsv1.File, to []string, w int) []string {
	t := r.d.kit.Env.Theme
	switch names, everyone := r.addressed(text); {
	case everyone:
		head += render.Dim(" · to every member", t)
	case len(names) > 0:
		head += render.Dim(" · to "+strs.And(names), t)
	}
	lines := markRows("", head+render.Dim(apart()+strs.When(timeOf(e.GetAt())), t), w, nil)
	if body := drawable(text); strings.TrimSpace(body) != "" {
		// Fall back to column 0 when the viewport is narrower than space.Lead
		lead, room := strings.Repeat(" ", space.Lead), w-space.Lead
		if room < 1 {
			lead, room = "", max(w, 1)
		}
		for _, line := range r.d.md.Lines(body, room, t) {
			if line == "" {
				lines = append(lines, "")
				continue
			}
			lines = append(lines, lead+line)
		}
	}
	recipients := ""
	if len(to) > 0 {
		names := make([]string, len(to))
		for i, member := range to {
			names[i] = r.who(member)
		}
		recipients = " · for " + strs.And(names)
	}
	if len(files) > 0 {
		lines = append(lines, make([]string, space.Gap)...)
	}
	for _, file := range files {
		about := render.Dim(" · "+strs.Bytes(file.GetSize())+recipients, t)
		lines = append(lines, markRows(render.Warm(t.Glyphs.Attach, t), render.Warm(plain(file.GetName()), t)+about, w, nil)...)
	}
	return lines
}

// Extracts deduplicated @mentioned member labels (or everyone=true for @all/@everyone) matching service mention rules.
func (r *room) addressed(text string) ([]string, bool) {
	var names []string
	seen := map[string]bool{}
	for _, match := range mentionShape().FindAllStringSubmatch(text, -1) {
		for handle := match[1]; handle != ""; {
			if strings.EqualFold(handle, "all") || strings.EqualFold(handle, "everyone") {
				return nil, true
			}
			if member := r.addressee(handle); member != nil {
				if !seen[member.GetId()] {
					seen[member.GetId()] = true
					names = append(names, label(member))
				}
				break
			}
			trimmed := strings.TrimRight(handle, "._:-")
			if trimmed == handle {
				break
			}
			handle = trimmed
		}
	}
	return names, false
}

// Finds the current member with the given handle (case-insensitive), or nil if none matches.
func (r *room) addressee(handle string) *roomsv1.Member {
	for _, member := range r.found.GetMembers() {
		if strings.EqualFold(member.GetHandle(), handle) {
			return member
		}
	}
	return nil
}

// Returns the maximum continuation grants for paused discussions, or 0 if unknown.
func (r *room) most() int {
	return cmp.Or(int(r.found.GetStatus().GetPause().GetMost()), int(r.d.caps.GetMaxContinues()))
}
