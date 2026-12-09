package policy

import (
	"fmt"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// authors maps each event kind to the actor kind that writes it in a room log, matching the authors that the store enforces on every
// write
var authors = map[string]string{room.KindMessage: room.ActorUser, room.KindReply: room.ActorMember, room.KindStart: room.ActorHost,
	room.KindSettlement: room.ActorHost, room.KindFailure: room.ActorHost, room.KindCancellation: room.ActorHost,
	room.KindDeferral: room.ActorHost, room.KindHalt: room.ActorHost, room.KindActivity: room.ActorHost,
	room.KindContinuation: room.ActorHost, room.KindRouted: room.ActorHost, room.KindAssignment: room.ActorHost,
	room.KindOutage: room.ActorHost, room.KindCreation: room.ActorSystem, room.KindRenaming: room.ActorSystem,
	room.KindDisbanding: room.ActorSystem, room.KindSettings: room.ActorSystem, room.KindMembers: room.ActorSystem,
	room.KindClaim: room.ActorSystem, room.KindLoss: room.ActorSystem}

// seats refuses a roster that can't hold a discussion, with the given subject at the start of the refusal. A discussion needs two to
// six members, and no two members may share an id, a handle or a profile regardless of case. Every handle is shaped like an id and
// addresses its own member, so no member takes @all or @everyone
func seats(roster []room.Member, subject string) error {
	if n := len(roster); n < MinMembers || n > MaxMembers {
		return broken("%s seats %s, and a discussion is held among %d to %d.", subject, strs.Count(n, "member"), MinMembers, MaxMembers)
	}
	ids, handles, profiles := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, member := range roster {
		id, handle, profile := strings.ToLower(member.ID), strings.ToLower(member.Handle), strings.ToLower(member.Profile)
		if member.Peer != nil {
			profile = strings.ToLower(member.Peer.Installation + "/" + member.Peer.Profile)
		}
		switch {
		case !shaped(member.Handle):
			return broken("%s seats the member %s without a valid handle.", subject, member.ID)
		case everyone[handle]:
			return broken("%s seats the member %s as @%s, which addresses every member at once.", subject, member.ID, member.Handle)
		case handles[handle]:
			return broken("%s seats two members with the handle @%s.", subject, member.Handle)
		case ids[id]:
			return broken("%s seats two members with the id %s.", subject, member.ID)
		case profiles[profile]:
			return broken("%s seats the profile %s twice.", subject, member.Answers())
		}
		ids[id], handles[handle], profiles[profile] = true, true, true
	}
	return nil
}

// same reports whether two rosters are one slice. Store.Rosters gives every event written under one roster the same slice, so follow
// checks each roster once
func same(a, b []room.Member) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
}

// seatOf returns the seat with the id on the roster, and false when the id is missing from the roster
func seatOf(roster []room.Member, id string) (room.Member, bool) {
	at := slices.IndexFunc(roster, func(member room.Member) bool { return member.ID == id })
	if at < 0 {
		return room.Member{}, false
	}
	return roster[at], true
}

// coordinatesOf returns the reply coordinates that a reply event or a reply outcome event carries, and false when the payload is another
// kind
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

// threadOf returns the thread for a message, continue, rest, pick or reply event, and false when the event is on no thread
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

// placed returns the turn that the reply coordinates name. It refuses a member missing from the roster, reply ids that the policy never
// makes, and a turn that puts the reply at another round or place
func placed(roster []room.Member, at room.Coordinates) (turn, error) {
	member, ok := seatOf(roster, at.Member)
	if !ok {
		return turn{}, broken("The log has a reply from %s, who was not seated in the room when the reply was written.", at.Member)
	}
	parsed, ok := parseTurn(at.Turn)
	switch {
	case !ok || !taskShape.MatchString(at.Task) || !messageShape.MatchString(at.Discussion) || !shaped(at.Thread):
		return turn{}, broken("The log has a reply from @%s with invalid reply ids.", member.Handle)
	case parsed.round != at.Round || parsed.index != at.Index || parsed.member != memberDigest(member):
		return turn{}, broken("The log has a reply from @%s, but its turn %s does not match the reply's position.", member.Handle,
			at.Turn)
	}
	return parsed, nil
}

// follow refuses an event log that can't support a decision, and returns by seq the roster the room seated when each event was written.
// The rosters give one roster per event in event order, the way Store.Rosters reads them, and Store.Rosters gives an empty list, never
// nil, when the log is empty. Nil is refused with every log, and a roster list with another length is refused too, so a caller that
// skips Store.Rosters gets a refusal and never a judgment under the wrong roster. Each event must come from the room, follow the previous
// event, have a unique id, come from the actor kind that writes its kind, and be well formed under its own roster.
// That roster must be able to hold a discussion. A settled reply must match its own turn, and no reply may report its outcome twice. A
// reply from a member who left the room stays valid history this way
func follow(found room.Room, events []room.Event, rosters [][]room.Member) (map[int64][]room.Member, error) {
	if rosters == nil {
		return nil, broken("The log came with no rosters for %s.", strs.Count(len(events), "event"))
	}
	if len(rosters) != len(events) {
		return nil, broken("The log came with %s for %s.", strs.Count(len(rosters), "roster"), strs.Count(len(events), "event"))
	}
	seated := make(map[int64][]room.Member, len(events))
	written := map[string]room.Event{}
	outcomes := map[string]room.Event{}
	var last int64
	var checked []room.Member
	for i, event := range events {
		switch {
		case event.Payload == nil:
			return nil, broken("The log holds the event %s, which says nothing.", event.ID)
		case event.Room != found.ID:
			return nil, broken("The given log has an event from the room %s, not from %s.", event.Room, found.ID)
		case event.Seq <= last:
			return nil, broken("The given log is out of order at the event %d.", event.Seq)
		case event.Epoch < 1 || event.Epoch > found.Epoch:
			return nil, broken("The log has the event %d from an epoch with no host.", event.Seq)
		}
		if _, twice := written[event.ID]; twice {
			return nil, broken("The log has two events with the id %s.", event.ID)
		}
		last = event.Seq
		kind := event.Kind()
		author, known := authors[kind]
		switch {
		case !known:
			return nil, broken("The log has an event with the unknown kind %s.", kind)
		case event.Actor.Kind != author:
			return nil, broken("The log has a %s event written by a %s.", kind, event.Actor.Kind)
		case author == room.ActorHost && event.Epoch == found.Epoch && event.Actor.ID != found.Authority:
			return nil, broken("The log holds the event %d, written by another icebath than the one that hosts the room.", event.Seq)
		}
		roster := rosters[i]
		if i == 0 || !same(roster, checked) {
			if err := seats(roster, fmt.Sprintf("The roster for the event %d", event.Seq)); err != nil {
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

// formed refuses an event that is not in the form the policy or the user writes for its kind, judged under the roster that the room
// seated when the event was written. The written map keeps every earlier event by id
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
		case !messageShape.MatchString(event.ID):
			return broken("The log has a user message with the invalid id %s.", event.ID)
		case !shaped(said.Thread):
			return broken("The log has a user message on an invalid thread.")
		case len(said.Text) > MaxTextBytes:
			return broken("The log has a user message over the message size limit.")
		}
	case room.Reply:
		member, _ := seatOf(roster, said.Member)
		switch {
		case event.Actor.ID != said.Member:
			return broken("The log holds a reply of @%s written by someone else.", member.Handle)
		case event.ID != "dmessage:"+taskDigest(said.Task):
			return broken("The log holds a reply of @%s under another id than its task gives it.", member.Handle)
		case Passed(said.Text) && len(said.Files) == 0:
			return broken("The log holds a reply of @%s that says nothing and shares nothing.", member.Handle)
		case len(said.Text) > MaxTextBytes:
			return broken("The log has a reply from @%s over the reply size limit.", member.Handle)
		}
		for _, to := range said.To {
			if _, ok := seatOf(roster, to); !ok {
				return broken("The log holds a reply of @%s that shares files with %s, who was not seated in the room when the reply was "+
					"written.", member.Handle, to)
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
			return broken("The log tells that the reply of @%s settled with a reply it does not hold before.", member.Handle)
		}
	case room.Failure:
		if said.Reason != "" && !kinds[said.Reason] {
			return broken("The log has the unknown failure kind %s.", said.Reason)
		}
	case room.Continuation:
		if !messageShape.MatchString(said.Discussion) || event.ID != continueID(said.Discussion, said.Grant) {
			return broken("The log lets a discussion go on under an id no Continue is made under.")
		}
	case room.Activity:
		if !messageShape.MatchString(said.Discussion) {
			return broken("The log settles a discussion that is not in the room.")
		}
	case room.Routed:
		return routedFormed(roster, event, said)
	case room.Assignment:
		return assignedFormed(roster, event, said)
	}
	return nil
}

// matches refuses a reply outcome event that does not match its turn: the seq that the member had read when the reply ended, and the
// event id for the outcome or the deferral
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
		return broken("The log's outcome for the reply %s has a different id or turn than its task.", at.Task)
	}
	return nil
}

// told refuses an outcome event for a task that already ended in the log. A task ends once at most, after any number of deferrals, and
// each deferral comes at a later try than the deferral before it. The outcomes map keeps the newest outcome event for each task so far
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
			return broken("The log tells twice how the reply %s ended.", at.Task)
		}
	}
	outcomes[at.Task] = event
	return nil
}
