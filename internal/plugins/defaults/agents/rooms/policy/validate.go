package policy

import (
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// authors maps each event kind to the actor kind authorized to write it.
var authors = sync.OnceValue(func() map[string]string {
	return map[string]string{room.KindMessage: room.ActorUser, room.KindReply: room.ActorMember, room.KindStart: room.ActorHost,
		room.KindSettlement: room.ActorHost, room.KindFailure: room.ActorHost, room.KindCancellation: room.ActorHost,
		room.KindDeferral: room.ActorHost, room.KindHalt: room.ActorHost, room.KindActivity: room.ActorHost,
		room.KindContinuation: room.ActorHost, room.KindRouted: room.ActorHost, room.KindAssignment: room.ActorHost,
		room.KindTools: room.ActorHost, room.KindOutage: room.ActorHost, room.KindCreation: room.ActorSystem,
		room.KindRenaming: room.ActorSystem, room.KindDisbanding: room.ActorSystem, room.KindSettings: room.ActorSystem,
		room.KindMembers: room.ActorSystem, room.KindClaim: room.ActorSystem, room.KindLoss: room.ActorSystem}
})

// seats validates that roster can host a discussion (2 to 6 members, unique case-insensitive IDs/handles/profiles, valid non-reserved handles).
func seats(roster []room.Member, subject string) error {
	if n := len(roster); n < MinMembers || n > MaxMembers {
		return broken("%s has %s, and a discussion requires %d to %d members.", subject, strs.Count(n, "member"), MinMembers, MaxMembers)
	}
	ids, handles, profiles := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, member := range roster {
		id, handle, profile := strings.ToLower(member.ID), strings.ToLower(member.Handle), strings.ToLower(member.Profile)
		if member.Peer != nil {
			profile = strings.ToLower(member.Peer.Installation + "/" + member.Peer.Profile)
		}
		switch {
		case !shaped(member.Handle):
			return broken("%s has member %s with an invalid handle.", subject, member.ID)
		case everyone()[handle]:
			return broken("%s assigns member %s the reserved handle @%s.", subject, member.ID, member.Handle)
		case handles[handle]:
			return broken("%s assigns two members the handle @%s.", subject, member.Handle)
		case ids[id]:
			return broken("%s assigns two members the ID %s.", subject, member.ID)
		case profiles[profile]:
			return broken("%s assigns profile %s twice.", subject, member.Answers())
		}
		ids[id], handles[handle], profiles[profile] = true, true, true
	}
	return nil
}

// same reports whether two slices share the same backing array so follow validates each distinct roster once.
func same(a, b []room.Member) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
}

// seatOf returns the member with id in roster, or false if missing.
func seatOf(roster []room.Member, id string) (room.Member, bool) {
	at := slices.IndexFunc(roster, func(member room.Member) bool { return member.ID == id })
	if at < 0 {
		return room.Member{}, false
	}
	return roster[at], true
}

// coordinatesOf extracts reply coordinates from a reply or outcome payload.
func coordinatesOf(payload room.Payload) (room.Coordinates, bool) {
	switch said := payload.(type) {
	case room.Reply:
		return said.Coordinates, true
	case room.Start:
		return said.Coordinates, true
	case room.Settlement:
		return said.Coordinates, true
	case room.Failure:
		return said.Coordinates, true
	case room.Cancellation:
		return said.Coordinates, true
	case room.Deferral:
		return said.Coordinates, true
	}
	return room.Coordinates{}, false
}

// threadOf returns the thread name for threaded room payloads.
func threadOf(event room.Event) (string, bool) {
	switch said := event.Payload.(type) {
	case room.Message:
		return said.Thread, true
	case room.Continuation:
		return said.Thread, true
	case room.Activity:
		return said.Thread, true
	case room.Routed:
		return said.Thread, true
	case room.Assignment:
		return said.Thread, true
	}
	if at, ok := coordinatesOf(event.Payload); ok {
		return at.Thread, true
	}
	return "", false
}

// placed validates reply coordinates against roster and checks that round, index, and member digest match the parsed turn ID.
func placed(roster []room.Member, at room.Coordinates) (turn, error) {
	member, ok := seatOf(roster, at.Member)
	if !ok {
		return turn{}, broken("The log contains a reply from %s, who was not seated when it was written.", at.Member)
	}
	parsed, ok := parseTurn(at.Turn)
	switch {
	case !ok || !taskShape().MatchString(at.Task) || !messageShape().MatchString(at.Discussion) || !shaped(at.Thread):
		return turn{}, broken("The log contains a reply from @%s with invalid coordinate IDs.", member.Handle)
	case parsed.round != at.Round || parsed.index != at.Index || parsed.member != memberDigest(member):
		return turn{}, broken("The log contains a reply from @%s with turn %s that does not match its position.", member.Handle,
			at.Turn)
	}
	return parsed, nil
}

// follow validates event log integrity, ordering, authors, rosters, and outcomes, returning each event roster keyed by sequence number.
func follow(found room.Room, events []room.Event, rosters [][]room.Member) (map[int64][]room.Member, error) {
	if rosters == nil {
		return nil, broken("The log has no rosters for %s.", strs.Count(len(events), "event"))
	}
	if len(rosters) != len(events) {
		return nil, broken("The log has %s for %s.", strs.Count(len(rosters), "roster"), strs.Count(len(events), "event"))
	}
	seated := make(map[int64][]room.Member, len(events))
	written := map[string]room.Event{}
	outcomes := map[string]room.Event{}
	var last int64
	var checked []room.Member
	for i, event := range events {
		switch {
		case event.Payload == nil:
			return nil, broken("The log contains event %s with a nil payload.", event.ID)
		case event.Room != found.ID:
			return nil, broken("The log contains an event from room %s instead of %s.", event.Room, found.ID)
		case event.Seq <= last:
			return nil, broken("The log is out of order at event %d.", event.Seq)
		case event.Epoch < 1 || event.Epoch > found.Epoch:
			return nil, broken("The log contains event %d from an epoch without a host.", event.Seq)
		}
		if _, twice := written[event.ID]; twice {
			return nil, broken("The log contains duplicate event ID %s.", event.ID)
		}
		last = event.Seq
		kind := event.Kind()
		author, known := authors()[kind]
		switch {
		case !known:
			return nil, broken("The log contains an event with unknown kind %s.", kind)
		case event.Actor.Kind != author:
			return nil, broken("The log contains a %s event written by actor kind %s.", kind, event.Actor.Kind)
		case author == room.ActorHost && event.Epoch == found.Epoch && event.Actor.ID != found.Authority:
			return nil, broken("The log contains event %d written by a different host than the room authority.", event.Seq)
		}
		roster := rosters[i]
		if i == 0 || !same(roster, checked) {
			if err := seats(roster, fmt.Sprintf("Roster for event %d", event.Seq)); err != nil {
				return nil, err
			}
			checked = roster
		}
		if err := formed(roster, event, written); err != nil {
			return nil, err
		}
		if err := told(event, outcomes); err != nil {
			return nil, err
		}
		written[event.ID] = event
		seated[event.Seq] = roster
	}
	return seated, nil
}

// formed validates an event payload against its active roster and prior events.
func formed(roster []room.Member, event room.Event, written map[string]room.Event) error {
	if at, ok := coordinatesOf(event.Payload); ok {
		parsed, err := placed(roster, at)
		if err != nil {
			return err
		}
		if err := matches(event, at, parsed); err != nil {
			return err
		}
	}
	switch said := event.Payload.(type) {
	case room.Message:
		switch {
		case !messageShape().MatchString(event.ID):
			return broken("The log contains a user message with invalid ID %s.", event.ID)
		case !shaped(said.Thread):
			return broken("The log contains a user message on an invalid thread.")
		case len(said.Text) > MaxTextBytes:
			return broken("The log contains a user message exceeding the text size limit.")
		}
	case room.Reply:
		member, _ := seatOf(roster, said.Member)
		switch {
		case event.Actor.ID != said.Member:
			return broken("The log contains a reply for @%s written by another actor.", member.Handle)
		case event.ID != "dmessage:"+taskDigest(said.Task):
			return broken("The log contains a reply from @%s with an ID that does not match its task.", member.Handle)
		case Passed(said.Text) && len(said.Files) == 0:
			return broken("The log contains an empty reply from @%s without files.", member.Handle)
		case len(said.Text) > MaxTextBytes:
			return broken("The log contains a reply from @%s exceeding the reply size limit.", member.Handle)
		}
		for _, to := range said.To {
			if _, ok := seatOf(roster, to); !ok {
				return broken("The log contains a reply from @%s sharing files with %s, who was not seated when it was written.",
					member.Handle, to)
			}
		}
	case room.Settlement:
		if said.Passed {
			return nil
		}
		reply, ok := written[said.Reply]
		posted, isReply := reply.Payload.(room.Reply)
		if !ok || !isReply || posted.Coordinates != said.Coordinates {
			member, _ := seatOf(roster, said.Member)
			return broken("The log settles a reply from @%s referencing a missing or mismatched reply.", member.Handle)
		}
	case room.Failure:
		if said.Reason != "" && !kinds()[said.Reason] {
			return broken("The log contains an unknown failure reason %s.", said.Reason)
		}
	case room.Continuation:
		if !messageShape().MatchString(said.Discussion) || event.ID != continueID(said.Discussion, said.Grant) {
			return broken("The log contains a continuation with an invalid ID.")
		}
	case room.Activity:
		if !messageShape().MatchString(said.Discussion) {
			return broken("The log contains an activity event for an unknown discussion.")
		}
	case room.Routed:
		return routedFormed(roster, event, said)
	case room.Assignment:
		return assignedFormed(roster, event, said)
	}
	return nil
}

// matches verifies that a reply outcome event seen sequence and event ID match its turn.
func matches(event room.Event, at room.Coordinates, parsed turn) error {
	var seen int64
	var id string
	switch said := event.Payload.(type) {
	case room.Settlement:
		seen, id = said.Seen, terminalID(at.Task)
	case room.Failure:
		seen, id = said.Seen, terminalID(at.Task)
	case room.Cancellation:
		seen, id = said.Seen, terminalID(at.Task)
	case room.Deferral:
		seen, id = said.Seen, deferredID(at.Task, said.Generation)
	default:
		return nil
	}
	if seen != parsed.seen || event.ID != id {
		return broken("The log contains an outcome for task %s with a mismatched ID or turn.", at.Task)
	}
	return nil
}

// told ensures a task has at most one terminal outcome and that any deferrals have strictly increasing generations.
func told(event room.Event, outcomes map[string]room.Event) error {
	at, ok := coordinatesOf(event.Payload)
	if !ok {
		return nil
	}
	var generation int64
	switch said := event.Payload.(type) {
	case room.Deferral:
		generation = said.Generation
	case room.Settlement, room.Failure, room.Cancellation:
	default:
		return nil
	}
	if prior, again := outcomes[at.Task]; again {
		before, deferred := prior.Payload.(room.Deferral)
		if !deferred || generation > 0 && generation <= before.Generation {
			return broken("The log contains multiple terminal outcomes for task %s.", at.Task)
		}
	}
	outcomes[at.Task] = event
	return nil
}
