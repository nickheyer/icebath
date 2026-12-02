package policy

import (
	"strings"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// Who writes the events of each kind, as the store has them written
var authors = map[string]string{room.KindMessage: room.ActorUser, room.KindReply: room.ActorMember, room.KindStart: room.ActorHost,
	room.KindSettlement: room.ActorHost, room.KindFailure: room.ActorHost, room.KindCancellation: room.ActorHost,
	room.KindDeferral: room.ActorHost, room.KindHalt: room.ActorHost, room.KindActivity: room.ActorHost,
	room.KindContinuation: room.ActorHost, room.KindOutage: room.ActorHost, room.KindCreation: room.ActorSystem,
	room.KindRenaming: room.ActorSystem, room.KindDisbanding: room.ActorSystem, room.KindClaim: room.ActorSystem,
	room.KindLoss: room.ActorSystem}

// Refusal of a room whose members no discussion can be held among: two to six, each addressed by a handle of its own whatever its case,
// and none by a handle that addresses everyone
func seats(found room.Room) error {
	if n := len(found.Members); n < MinMembers || n > MaxMembers {
		return broken("The room seats %d members, and a discussion is held among %d to %d.", n, MinMembers, MaxMembers)
	}
	handles := map[string]bool{}
	for _, member := range found.Members {
		handle := strings.ToLower(member.Handle)
		if !shaped(member.Handle) || everyone[handle] || handles[handle] {
			return broken("The member %s of the room has no handle of its own to be addressed by.", member.ID)
		}
		handles[handle] = true
	}
	return nil
}

// Where a reply stands, for the payload of an event of a reply; false for any other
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

// Thread an event is on, false for an event of no thread
func threadOf(event room.Event) (string, bool) {
	switch said := event.Payload.(type) {
	case room.Message:
		return said.Thread, true
	case room.Continuation:
		return said.Thread, true
	case room.Activity:
		return said.Thread, true
	}
	if at, ok := coordinatesOf(event.Payload); ok {
		return at.Thread, true
	}
	return "", false
}

// What the turn of a reply says of it, refused unless the reply is of a member the room seats, under the ids the policy makes, and at
// the round and the place its turn names
func placed(found room.Room, at room.Coordinates) (turn, error) {
	member, ok := found.Member(at.Member)
	if !ok {
		return turn{}, broken("The log holds a reply of %s, whom the room does not seat.", at.Member)
	}
	parsed, ok := parseTurn(at.Turn)
	switch {
	case !ok || !taskShape.MatchString(at.Task) || !messageShape.MatchString(at.Discussion) || !shaped(at.Thread):
		return turn{}, broken("The log holds a reply of @%s under ids no reply of a room is made under.", member.Handle)
	case parsed.round != at.Round || parsed.index != at.Index || parsed.member != memberDigest(member):
		return turn{}, broken("The log holds a reply of @%s whose turn %s puts it elsewhere than the reply says it stands.", member.Handle,
			at.Turn)
	}
	return parsed, nil
}

// Refusal of events no decision can be made from: each of the room, after the one before it, under an id of its own, written as the
// room's writers write its kind, and well formed as the policy writes it; a reply that settled with a reply of its own turn, and no
// reply told twice how it ended
func follow(found room.Room, events []room.Event) error {
	written := map[string]room.Event{}
	outcomes := map[string]room.Event{}
	var last int64
	for _, event := range events {
		switch {
		case event.Payload == nil:
			return broken("The log holds the event %s, which says nothing.", event.ID)
		case event.Room != found.ID:
			return broken("The log handed over holds an event of the room %s, not of %s.", event.Room, found.ID)
		case event.Seq <= last:
			return broken("The log handed over is not in the order it was written, at the event %d.", event.Seq)
		case event.Epoch < 1 || event.Epoch > found.Epoch:
			return broken("The log holds the event %d from a time the room was not hosted at.", event.Seq)
		}
		if _, twice := written[event.ID]; twice {
			return broken("The log holds two events of the id %s.", event.ID)
		}
		last = event.Seq
		kind := event.Kind()
		author, known := authors[kind]
		switch {
		case !known:
			return broken("The log holds an event of the kind %s, which no room writes.", kind)
		case event.Actor.Kind != author:
			return broken("The log holds an event of the kind %s written by a %s.", kind, event.Actor.Kind)
		case author == room.ActorHost && event.Epoch == found.Epoch && event.Actor.ID != found.Authority:
			return broken("The log holds the event %d, written by another icebath than the one that hosts the room.", event.Seq)
		}
		if err := formed(found, event, written); err != nil {
			return err
		}
		if err := told(event, outcomes); err != nil {
			return err
		}
		written[event.ID] = event
	}
	return nil
}

// Refusal of an event that is not as the policy and the person write its kind; written holds the events before it
func formed(found room.Room, event room.Event, written map[string]room.Event) error {
	if at, ok := coordinatesOf(event.Payload); ok {
		parsed, err := placed(found, at)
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
			return broken("The log holds a message of the person under the id %s, which no message is sent under.", event.ID)
		case !shaped(said.Thread):
			return broken("The log holds a message of the person on a thread no message is sent on.")
		case len(said.Text) > MaxTextBytes:
			return broken("The log holds a message of the person longer than a message may be.")
		}
	case room.Reply:
		member, _ := found.Member(said.Member)
		switch {
		case event.Actor.ID != said.Member:
			return broken("The log holds a reply of @%s written by someone else.", member.Handle)
		case event.ID != "dmessage:"+taskDigest(said.Task):
			return broken("The log holds a reply of @%s under another id than its task gives it.", member.Handle)
		case Passed(said.Text) && len(said.Files) == 0:
			return broken("The log holds a reply of @%s that says nothing and shares nothing.", member.Handle)
		case len(said.Text) > MaxTextBytes:
			return broken("The log holds a reply of @%s longer than a reply may be.", member.Handle)
		}
		for _, to := range said.To {
			if _, ok := found.Member(to); !ok {
				return broken("The log holds a reply of @%s that shares files with %s, whom the room does not seat.", member.Handle, to)
			}
		}
	case room.Settlement:
		if said.Passed {
			return nil
		}
		reply, ok := written[said.Reply]
		posted, isReply := reply.Payload.(room.Reply)
		if !ok || !isReply || posted.Coordinates != said.Coordinates {
			member, _ := found.Member(said.Member)
			return broken("The log tells that the reply of @%s settled with a reply it does not hold before.", member.Handle)
		}
	case room.Failure:
		if said.Reason != "" && !kinds[said.Reason] {
			return broken("The log tells a failure as %s, which is no word a failure is told by.", said.Reason)
		}
	case room.Continuation:
		if !messageShape.MatchString(said.Discussion) || event.ID != continueID(said.Discussion, said.Grant) {
			return broken("The log lets a discussion go on under an id no Continue is made under.")
		}
	case room.Activity:
		if !messageShape.MatchString(said.Discussion) {
			return broken("The log tells a discussion came to rest that is no discussion of the room.")
		}
	}
	return nil
}

// Refusal of an event of a reply that is not where its turn says: what the member had read when it ended, and the id of the event that
// tells how it ended or that it was put off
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
		return broken("The log tells how the reply %s ended under another id or turn than its task gives it.", at.Task)
	}
	return nil
}

// Refusal of an event that tells how a reply ended when the log told so before: once at most for good, after any number of times it was
// put off, each at a later try than the one before. outcomes holds the last such event of each task so far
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
