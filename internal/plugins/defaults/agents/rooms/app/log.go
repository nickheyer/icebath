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

// Kinds of the events of the log of a room, as the service names them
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
	kindHalt         = "room.stop_requested"
	kindActivity     = "room.activity"
	kindContinuation = "room.continued"
	kindOutage       = "member.unavailable"
	kindClaim        = "authority.claimed"
	kindLoss         = "authority.lost"
)

// How room.activity says a discussion came to rest when it paused at the most it may take, rather than with every member having had its say
const restBounded = "bounded"

// Id of the actor of a message the user at this computer sent
const localActor = "local"

// A handle named after an @ in a text, as the rooms read who a message asks
var mentionShape = regexp.MustCompile(`(?i)@([A-Za-z0-9][A-Za-z0-9._:-]*)`)

// Words the service gives for why something happened that the screen says in plain words
var reasons = map[string]string{
	"max_messages":                   "it reached its reply limit",
	"max_rounds":                     "it reached its round limit",
	"silent_round":                   "a round went by with no reply",
	"superseded_by_newer_user_event": "a newer message took its place",
	"outcome_unknown":                "it is not known whether it answered",
	"turn_deadline_exceeded":         "it ran out of time",
}

// A reason of the service in plain words: one the screen knows in its own, any other with spaces for its underscores
func plainly(reason string) string {
	if words, known := reasons[reason]; known {
		return words
	}
	return strings.ReplaceAll(strings.TrimSpace(reason), "_", " ")
}

// Member of the room by its id, nil for one it does not seat
func (r *room) member(id string) *roomsv1.Member {
	for _, member := range r.found.GetMembers() {
		if member.GetId() == id {
			return member
		}
	}
	return nil
}

// What a user reads for the member of the id: its name, otherwise its handle, otherwise the id for one the room does not seat
func (r *room) who(id string) string {
	return cmp.Or(label(r.member(id)), id)
}

// What a user reads for who wrote a message: the name the message came with, empty for the user at this computer, whom the screen
// addresses as such
func sender(actor *roomsv1.Actor) string {
	if actor.GetId() == localActor || actor.GetId() == "" {
		return ""
	}
	return cmp.Or(strings.TrimSpace(actor.GetName()), actor.GetId())
}

// What the member of a reply not over does now, in the words of the room. Empty for a standing that is no reply not over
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

// What an approval a member asks for says: the command it would run, otherwise the heading of the prompt, otherwise what it was flagged as
func asked(who string, ask *roomsv1.Approval) string {
	switch {
	case strings.TrimSpace(ask.GetCommand()) != "":
		return who + " asks to run " + strs.Line(ask.GetCommand())
	case strings.TrimSpace(ask.GetTitle()) != "":
		return who + " asks: " + strs.Line(ask.GetTitle())
	}
	return who + " asks for your approval: " + strs.Line(ask.GetReason())
}

// What a reply or the preparation of the room that waits on the user says
func waited(who string, wait *roomsv1.Pending, why string) string {
	switch wait.GetStatus() {
	case stalled:
		return "The members could not be given their replies: " + strs.Line(cmp.Or(why, wait.GetReason()))
	case indeterminate:
		return doing(indeterminate, who)
	}
	if reason := plainly(wait.GetReason()); reason != "" {
		return doing(deferred, who) + ": " + reason
	}
	return doing(deferred, who)
}

// Lines of one event of the log at the width, none for an event that shows nothing, such as a discussion that came to rest with every
// member having had its say or a reply that ended with the message it posted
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
		name := cmp.Or(label(r.member(id)), strings.TrimSpace(e.GetActor().GetName()), id)
		head := render.Heading(name, t)
		if handle := r.member(id).GetHandle(); handle != "" && handle != name {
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
		if why := cmp.Or(strs.Line(failure.GetError()), plainly(failure.GetReason())); why != "" {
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
		return note(cmp.Or(creation.GetName(), r.Title())+" was created with "+strs.And(names), render.Dim)
	case kindRenaming:
		return note("Renamed to "+e.GetRenaming().GetName(), render.Dim)
	case kindDisbanding:
		return note("Disbanded permanently", render.Dim)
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
		if why := cmp.Or(strs.Line(outage.GetError()), plainly(outage.GetReason())); why != "" {
			text += ": " + why
		}
		return note(text, render.Bad)
	case kindClaim:
		claim := e.GetClaim()
		text := "The room is hosted by " + claim.GetAuthority() + " from this point, taken over from " + claim.GetPrevious()
		if claim.GetPromoted() {
			text = "The room was continued at " + claim.GetAuthority() + " from its saved copy, because " + claim.GetPrevious() +
				" no longer hosted it"
		}
		if why := strs.Line(claim.GetReason()); why != "" {
			text += ": " + why
		}
		return note(text, render.Warm)
	case kindLoss:
		loss := e.GetLoss()
		return note(loss.GetAuthority()+" took the room over from "+loss.GetPrevious()+", which no longer hosts it", render.Warm)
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
	lines := markRows("", head+render.Dim(apart+render.When(timeOf(e.GetAt())), t), w, nil)
	if strings.TrimSpace(text) != "" {
		// A log too narrow for a column of text past space.Lead sets the text at its first column
		lead, room := strings.Repeat(" ", space.Lead), w-space.Lead
		if room < 1 {
			lead, room = "", max(w, 1)
		}
		for _, line := range r.d.md.Lines(text, room, t) {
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
		about := render.Dim(" · "+render.Bytes(file.GetSize())+recipients, t)
		lines = append(lines, markRows(render.Warm(t.Glyphs.Attach, t), render.Warm(file.GetName(), t)+about, w, nil)...)
	}
	return lines
}

// Members a text addresses by @ and their handles, in the order it names them, each once, as the rooms read who is asked: whether it
// addresses every member through @all or @everyone, and otherwise the names of the members whose handles it names. A handle a sentence ends
// is read without the marks after it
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

// Member of the room addressed by the handle, whatever its case, nil for none
func (r *room) addressee(handle string) *roomsv1.Member {
	for _, member := range r.found.GetMembers() {
		if strings.EqualFold(member.GetHandle(), handle) {
			return member
		}
	}
	return nil
}

// Most times a discussion is let go on after it paused, as the room or the limits of the rooms say. Zero while neither is known
func (r *room) most() int {
	return cmp.Or(int(r.found.GetStatus().GetPause().GetMost()), int(r.d.caps.GetMaxContinues()))
}
