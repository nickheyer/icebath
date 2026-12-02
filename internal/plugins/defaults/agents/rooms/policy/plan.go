package policy

import (
	"math"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// Words a room.activity tells why a discussion came to rest by
const (
	// A round went by in which no member posted a reply
	silentRound = "silent_round"
	// The discussion took the most rounds, or the most replies, its limits and its Continues give it
	mostRounds   = "max_rounds"
	mostMessages = "max_messages"
)

// A member's place in a round of a discussion
type place struct {
	round  int
	member string
}

// What comes next for the room from what the index hands over. Validates the events on the way and fails on a log it cannot follow
func Plan(found room.Room, shot room.Snapshot, limits Limits) (Decision, error) {
	if shot.Thread == "" || !found.Live() || found.Latest > shot.Through {
		return Decision{Kind: Idle}, nil
	}
	if limits.Rounds < 1 || limits.Messages < 1 {
		return Decision{}, broken("A discussion goes one round and one reply at least, and the settings give it %d rounds and %d replies.",
			limits.Rounds, limits.Messages)
	}
	if err := seats(found); err != nil {
		return Decision{}, err
	}
	if err := follow(found, shot.Events); err != nil {
		return Decision{}, err
	}
	// The message the discussion answers is the newest of the person on its thread, as the index holds the thread at it
	var source room.Event
	var asked room.Message
	committed := map[string]bool{}
	for _, event := range shot.Events {
		if thread, ok := threadOf(event); ok && thread != shot.Thread {
			return Decision{}, broken("The index handed over the thread %s with an event of the thread %s.", shot.Thread, thread)
		}
		if event.Seq > shot.Through {
			return Decision{}, broken("The index handed over the event %d, past the event %d it read through.", event.Seq, shot.Through)
		}
		switch said := event.Payload.(type) {
		case room.Message:
			source, asked = event, said
		case room.Settlement:
			if !said.Passed {
				committed[said.Reply] = true
			}
		}
	}
	switch {
	case source.ID == "":
		return Decision{}, broken("The index handed over the thread %s with no message of the person on it.", shot.Thread)
	case source.Seq <= shot.Stopped:
		return Decision{}, broken("The index handed over the discussion %s, which a stop of the work of the room ended.", source.ID)
	}
	// Messages of the thread are the person's and the replies whose turn settled with them; those of the discussion are the replies to
	// its message, with how each reply of it ended and the Continues it was given
	var thread, replies []room.Event
	ended := map[place]bool{}
	continues, continued := 0, int64(0)
	for _, event := range shot.Events {
		if at, ok := coordinatesOf(event.Payload); ok && at.Discussion == source.ID {
			if parsed, _ := parseTurn(at.Turn); parsed.source != source.Seq {
				return Decision{}, broken("The log holds a reply to the discussion %s whose turn names another message.", source.ID)
			}
		}
		switch said := event.Payload.(type) {
		case room.Message:
			thread = append(thread, event)
		case room.Reply:
			if !committed[event.ID] {
				continue
			}
			thread = append(thread, event)
			if said.Discussion == source.ID {
				replies = append(replies, event)
			}
		case room.Settlement, room.Failure, room.Cancellation, room.Deferral:
			if at, _ := coordinatesOf(said); at.Discussion == source.ID {
				ended[place{round: at.Round, member: at.Member}] = true
			}
		case room.Continuation:
			if said.Discussion == source.ID {
				continues, continued = continues+1, event.Seq
			}
		}
	}
	if continues > room.MaxContinues {
		return Decision{}, broken("The log lets the discussion %s go on %d times, past the %d a discussion may.", source.ID, continues,
			room.MaxContinues)
	}
	// Each Continue gives the discussion its rounds and its replies once more
	rounds, messages := scaled(limits.Rounds, continues+1), scaled(limits.Messages, continues+1)
	// The event that says the discussion came to rest, from the reserve as what the host says of the replies before it is, so a room
	// whose last replies filled it still tells their discussion ended
	rest := func(status, reason string) (Decision, error) {
		return Decision{Kind: Rest, Draft: room.Draft{Binding: found.Binding(), ID: activityID(source.ID, reason, continues),
			Payload: room.Activity{Discussion: source.ID, Thread: shot.Thread, Status: status, Reason: reason}, After: shot.Through,
			Fenced: true, Reserve: true}}, nil
	}
	if len(replies) >= messages {
		return rest(room.ActivityBounded, mostMessages)
	}
	// A discussion let go on resumes at the round after the last one a reply was posted in before the newest Continue, every member
	// answering there when no reply addressed anyone
	resume := -1
	if continues > 0 {
		last := -1
		for _, event := range replies {
			if said, _ := event.Payload.(room.Reply); event.Seq < continued {
				last = max(last, said.Round)
			}
		}
		resume = last + 1
	}
	cited := unaddressed(replies, found.Members)
	for round := 0; round < rounds; round++ {
		responders := cited
		if round == 0 {
			responders = addressed([]string{asked.Text}, found.Members, true)
		}
		if len(responders) == 0 && round == resume {
			responders = found.Members
		}
		for index, member := range rotate(responders, round) {
			watermark := max(shot.Watermarks[member.ID], 0)
			window, files := hand(thread, watermark, source.Seq, member)
			if len(window) == 0 || (ended[place{round: round, member: member.ID}] && len(files) == 0) {
				continue
			}
			return admit(found, shot.Thread, source, asked, member, index, round, watermark, window, files)
		}
		if !slices.ContainsFunc(replies, func(event room.Event) bool {
			said, _ := event.Payload.(room.Reply)
			return said.Round == round
		}) {
			return rest(room.ActivitySettled, silentRound)
		}
		if round == rounds-1 {
			return rest(room.ActivityBounded, mostRounds)
		}
	}
	return Decision{}, broken("The discussion %s went past its last round without coming to rest.", source.ID)
}

// The limit given once for each of the times, as many as an int holds at most
func scaled(limit, times int) int {
	if limit > math.MaxInt/times {
		return math.MaxInt
	}
	return limit * times
}

// The members in the order they answer in the round: rotated by the round, so each round a different one goes first
func rotate(members []room.Member, round int) []room.Member {
	if len(members) == 0 {
		return nil
	}
	shift := round % len(members)
	return append(slices.Clone(members[shift:]), members[:shift]...)
}

// Messages of the thread the member is handed for its next reply, and the files of them that are for it: those after what it read, from
// the oldest on as many as one reply takes. When those would stop short of the message the discussion answers, the messages before that
// message are left out instead, so a reply always answers its message
func hand(thread []room.Event, watermark, source int64, member room.Member) ([]room.Event, []room.Bound) {
	window, files := handed(thread, watermark, member)
	if n := len(window); n > 0 && window[n-1].Seq < source {
		return handed(thread, source-1, member)
	}
	return window, files
}

// Messages of the thread after the seq given, from the oldest on as many as one reply takes in messages, files and their bytes, and the
// files of them that are for the member, each file once
func handed(thread []room.Event, after int64, member room.Member) ([]room.Event, []room.Bound) {
	var window []room.Event
	var files []room.Bound
	var size int64
	listed := map[string]bool{}
	for _, event := range thread {
		if event.Seq <= after {
			continue
		}
		var fresh []room.Bound
		grown := size
		for _, file := range sharedWith(event, member) {
			if !listed[file.ID] {
				fresh, grown = append(fresh, file), grown+file.Size
			}
		}
		if len(window) == room.MaxInputEvents || len(files)+len(fresh) > room.MaxTaskFiles || grown > room.MaxTaskBytes {
			break
		}
		for _, file := range fresh {
			listed[file.ID] = true
		}
		window, files, size = append(window, event), append(files, fresh...), grown
	}
	return window, files
}

// Files of a message of the thread that are for the member, each with the event it came with: every file of a message of the person, and
// those of a reply of another member that names the member among those its files are for, or names none
func sharedWith(event room.Event, member room.Member) []room.Bound {
	var files []room.File
	switch said := event.Payload.(type) {
	case room.Message:
		files = said.Files
	case room.Reply:
		if said.Member == member.ID || (len(said.To) > 0 && !slices.Contains(said.To, member.ID)) {
			return nil
		}
		files = said.Files
	}
	var out []room.Bound
	for _, file := range files {
		out = append(out, room.Bound{File: file, Event: event.ID})
	}
	return out
}

// The decision to admit the reply of the member at its place in the round, handed the messages of the window and their files for it
func admit(found room.Room, thread string, source room.Event, asked room.Message, member room.Member, index, round int, watermark int64,
	window []room.Event, files []room.Bound) (Decision, error) {
	text, err := prompt(found, member, window, direct(found, asked, member, round))
	if err != nil {
		return Decision{}, err
	}
	seqs := make([]int64, len(window))
	for i, event := range window {
		seqs[i] = event.Seq
	}
	seen := seqs[len(seqs)-1]
	identity := room.Identity{Room: found.ID, Thread: thread, Turn: turnID(source.Seq, round, index, seen, member)}
	work := room.Work{Member: member.ID, Discussion: source.ID, Source: source.Seq, Index: index, Round: round, Prompt: text,
		Input: room.Input{Watermark: watermark, Seqs: seqs}, Seen: seen, Files: files}
	if identity.Task, err = taskID(identity, work); err != nil {
		return Decision{}, err
	}
	return Decision{Kind: Admit, Identity: identity, Work: work}, nil
}
