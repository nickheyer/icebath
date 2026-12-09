package app

import (
	"cmp"
	"regexp"
	"strconv"
	"strings"

	roomsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Room log event kinds, spelled the way the service sends them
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
	kindHalt         = "room.stop_requested"
	kindActivity     = "room.activity"
	kindContinuation = "room.continued"
	kindOutage       = "member.unavailable"
	kindClaim        = "authority.claimed"
	kindLoss         = "authority.lost"
)

// The room.activity status for a discussion that came to rest by pausing at its round or reply limit, rather than after every member had
// its say
const restBounded = "bounded"

// Actor id on messages the local user sent
const localActor = "local"

// A handle written after an @ in a text, matched the same way the rooms service finds the members a message addresses
var mentionShape = regexp.MustCompile(`(?i)@([A-Za-z0-9][A-Za-z0-9._:-]*)`)

// Plain wording for the reason codes the rooms policy and the reply runtime write: why a discussion came to rest, why a reply was
// stopped, put off or failed, and why the members could not be given their replies
var reasons = map[string]string{
	"max_messages":                "it reached its reply limit",
	"max_rounds":                  "it reached its round limit",
	"silent_round":                "a round went by with no reply",
	"superseded_by_newer_message": "a newer message took its place",
	"member_unavailable":          "the member was not available",
	"member_unreachable":          "the member could not be reached",
	"member_unseated":             "the member could not be seated again",
	"outcome_unknown":             "it is not known whether it answered",
	"run_cut_off":                 "its run was cut off again and again",
	"turn_deadline_exceeded":      "it ran out of time",
	"prepare_failed":              "the room could not be prepared",
}

// A reason code: lowercase words and digits joined by underscores
var codeShape = regexp.MustCompile(`^[a-z0-9]+(?:_[a-z0-9]+)*$`)

// Puts a service reason in plain words: known codes get their own wording, any other code gets spaces for its underscores, and a reason
// in words keeps its words on one line
func plainly(reason string) string {
	reason = strings.TrimSpace(reason)
	if words, known := reasons[reason]; known {
		return words
	}
	if codeShape.MatchString(reason) {
		return strings.ReplaceAll(reason, "_", " ")
	}
	return plain(reason)
}

// Room member with the id, nil when the room has no such member
func (r *room) member(id string) *roomsv1.Member {
	for _, member := range r.found.GetMembers() {
		if member.GetId() == id {
			return member
		}
	}
	return nil
}

// Display label for the member with the id: its name, otherwise its handle. A member the room no longer seats is named as the newest
// roster change in the loaded log that lists it seated it, and the id itself names a member none of them lists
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

// Display label for a message sender: the name sent with the message, otherwise the actor id. It is empty when the local user sent the
// message, since the screen calls that user You
func sender(actor *roomsv1.Actor) string {
	if actor.GetId() == localActor || actor.GetId() == "" {
		return ""
	}
	return cmp.Or(plain(actor.GetName()), plain(actor.GetId()))
}

// Describes what the member is doing on an unfinished reply, in room wording. Empty for other states
func doing(status, who string) string {
	switch status {
	case queued:
		return who + " waits to answer"
	case running:
		return who + " is answering"
	case stopping:
		return who + " is being stopped"
	case indeterminate:
		return "It is not known whether " + who + " answered"
	case deferred:
		return who + " will answer later"
	}
	return ""
}

// Describes a member approval request: the command it would run, otherwise the prompt heading, otherwise the reason given
func asked(who string, ask *roomsv1.Approval) string {
	if command := plain(ask.GetCommand()); command != "" {
		return who + " asks to run " + command
	}
	if title := plain(ask.GetTitle()); title != "" {
		return who + " asks: " + title
	}
	return who + " asks for your approval: " + plain(ask.GetReason())
}

// Describes a reply or room preparation that waits on the user
func waited(who string, wait *roomsv1.Pending, why string) string {
	switch wait.GetStatus() {
	case stalled:
		return "The members could not be given their replies: " + plain(cmp.Or(why, wait.GetReason()))
	case indeterminate:
		return doing(indeterminate, who)
	}
	if reason := plainly(wait.GetReason()); reason != "" {
		return doing(deferred, who) + ": " + reason
	}
	return doing(deferred, who)
}

// Renders one log event at the width. Events that show nothing, like a discussion that came to rest after every member had its say or a
// reply that ended with the message it posted, give nil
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
			return note(who+" started answering again, the "+strs.Place(int(start.GetGeneration()))+" try", render.Dim)
		}
		return note(who+" started answering", render.Dim)
	case kindSettlement:
		if settlement := e.GetSettlement(); settlement.GetPassed() {
			return note(r.who(settlement.GetCoordinates().GetMember())+" passed", render.Dim)
		}
		return nil
	case kindFailure:
		failure := e.GetFailure()
		text := r.who(failure.GetCoordinates().GetMember()) + " could not answer"
		if why := cmp.Or(plain(failure.GetError()), plainly(failure.GetReason())); why != "" {
			text += ": " + why
		}
		return note(text, render.Bad)
	case kindCancellation:
		cancellation := e.GetCancellation()
		text := r.who(cancellation.GetCoordinates().GetMember()) + " was stopped"
		if why, known := reasons[cancellation.GetReason()]; known {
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
			routing = "the lead, " + r.who(settings.GetLead()) + ", gives each message to the members who answer it"
		case "auto":
			routing = "the room picks the members who answer each message"
		}
		purpose := "no purpose is set"
		if text := plain(settings.GetPurpose()); text != "" {
			purpose = "the purpose is \"" + text + "\""
		}
		text := "The room settings changed: " + strs.And([]string{routing, purpose})
		if notes := plain(settings.GetNotes()); notes != "" {
			return note(text+". The notes say: "+notes, render.Dim)
		}
		return note(text+". The room has no notes", render.Dim)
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
			return note("The members were reordered: "+strs.And(seats), render.Dim)
		}
		return note("The members changed: "+strs.And(changes), render.Dim)
	case kindRouted:
		routed := e.GetRouted()
		switch {
		case routed.GetFallback():
			return note("The room could not pick who answers, so every member answers", render.Dim)
		case routed.GetEveryone():
			return note("The room gave the message to every member", render.Dim)
		}
		names := make([]string, len(routed.GetMembers()))
		for i, id := range routed.GetMembers() {
			names[i] = r.who(id)
		}
		return note("The room gave the message to "+strs.And(names), render.Dim)
	case kindAssignment:
		assignment := e.GetAssignment()
		lead := r.who(assignment.GetLead())
		if assignment.GetFallback() {
			return note("The lead, "+lead+", takes the message itself", render.Dim)
		}
		names := make([]string, len(assignment.GetMembers()))
		for i, id := range assignment.GetMembers() {
			names[i] = r.who(id)
		}
		return note("The lead, "+lead+", gave the message to "+strs.And(names), render.Dim)
	case kindHalt:
		return note("The work in the room was stopped", render.Dim)
	case kindActivity:
		if activity := e.GetActivity(); activity.GetStatus() == restBounded {
			text := "The discussion paused"
			if why := plainly(activity.GetReason()); why != "" {
				text += ": " + why
			}
			return note(text, render.Warm)
		}
		return nil
	case kindContinuation:
		text := "You continued the discussion"
		if grant := int(e.GetContinuation().GetGrant()); grant > 0 {
			text += ", the " + strs.Place(grant) + " time"
			if most := r.most(); most > 0 {
				text += " of " + strconv.Itoa(most)
			}
		}
		return note(text, render.Dim)
	case kindOutage:
		outage := e.GetOutage()
		text := "The members could not be given their replies"
		if why := cmp.Or(plain(outage.GetError()), plainly(outage.GetReason())); why != "" {
			text += ": " + why
		}
		return note(text, render.Bad)
	case kindClaim:
		claim := e.GetClaim()
		authority, previous := plain(claim.GetAuthority()), plain(claim.GetPrevious())
		text := "The room is hosted by " + authority + " from this point, taken over from " + previous
		if claim.GetPromoted() {
			text = "The room was continued at " + authority + " from its saved copy, because " + previous + " no longer hosted it"
		}
		if why := plain(claim.GetReason()); why != "" {
			text += ": " + why
		}
		return note(text, render.Warm)
	case kindLoss:
		loss := e.GetLoss()
		return note(plain(loss.GetAuthority())+" took the room over from "+plain(loss.GetPrevious())+", which no longer hosts it", render.Warm)
	}
	return nil
}

// message returns a message's lines at space.Lead: a head with the sender, the addressed members and the time, right over its text drawn as
// markdown, then a block apart its files with their names, sizes and recipients, each file's mark in the mark column.
func (r *room) message(head string, e *roomsv1.Event, text string, files []*roomsv1.File, to []string, w int) []string {
	t := r.d.kit.Env.Theme
	switch names, everyone := r.addressed(text); {
	case everyone:
		head += render.Dim(" · to every member", t)
	case len(names) > 0:
		head += render.Dim(" · to "+strs.And(names), t)
	}
	lines := markRows("", head+render.Dim(apart+strs.When(timeOf(e.GetAt())), t), w, nil)
	if body := drawable(text); strings.TrimSpace(body) != "" {
		// A log too narrow for a column of text past space.Lead sets the text at its first column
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

// Finds the members a text addresses by @handle, the same way the rooms service reads them: true when it addresses every member through
// @all or @everyone, otherwise the names of the addressed members, in mention order and each once. A handle at the end of a sentence is
// read without the punctuation after it
func (r *room) addressed(text string) ([]string, bool) {
	var names []string
	seen := map[string]bool{}
	for _, match := range mentionShape.FindAllStringSubmatch(text, -1) {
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

// Room member with the handle, compared case-insensitively, nil when none matches
func (r *room) addressee(handle string) *roomsv1.Member {
	for _, member := range r.found.GetMembers() {
		if strings.EqualFold(member.GetHandle(), handle) {
			return member
		}
	}
	return nil
}

// Continue limit for a paused discussion, from the room status, otherwise from the room limits. Zero while neither is known
func (r *room) most() int {
	return cmp.Or(int(r.found.GetStatus().GetPause().GetMost()), int(r.d.caps.GetMaxContinues()))
}
