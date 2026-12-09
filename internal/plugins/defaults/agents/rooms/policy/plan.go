package policy

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// The reasons that a room.activity event gives for a discussion that came to rest
const (
	// silentRound rests a discussion after a round in which no member posted a reply
	silentRound = "silent_round"
	// mostRounds and mostMessages pause a discussion that used up the rounds or the replies that its limits and its continues allow
	mostRounds   = "max_rounds"
	mostMessages = "max_messages"
)

// Route asks the router call who answers the message of the discussion. Draft is the room.routed event that records the pick, fenced
// on the seq the index read through, with every member answering until the runtime fills in the pick with Routing
const Route = "route"

// What a scheduled job writes into a room is a message of the user whose author id starts with PostPrefix for a result and with
// NoticePrefix for a notice that a run failed, which Scheduled tells apart as ScheduledPost and ScheduledNotice
const (
	PostPrefix      = "cron:"
	NoticePrefix    = "cron-notice:"
	ScheduledPost   = "post"
	ScheduledNotice = "notice"
)

// Scheduled returns ScheduledNotice or ScheduledPost for the author of a message that a scheduled job posted, and "" for the user
func Scheduled(actor room.Actor) string {
	switch {
	case actor.Kind != room.ActorUser:
		return ""
	case strings.HasPrefix(actor.ID, NoticePrefix):
		return ScheduledNotice
	case strings.HasPrefix(actor.ID, PostPrefix):
		return ScheduledPost
	}
	return ""
}

// Who answers the first round of a discussion, and who gave the message to them
type opener struct {
	members []room.Member
	// The lead that gave the message to the members, nil when no lead did, and the task in which the lead picked them
	lead *room.Member
	task string
	// The router call gave the message to some of the members and not to every one
	routed bool
}

// place keys a member turn by its round and its member id
type place struct {
	round  int
	member string
}

// Plan decides what comes next for the room from the snapshot that the index gives, and refuses a log that it can't follow. The
// rosters give the roster that the room seated when each snapshot event was written, one per event in event order, the way
// Store.Rosters reads them, and follow refuses a roster list of any other length. Each event is checked under its own roster, so a
// reply from a member who left the room stays valid history, and each reply author keeps the handle and the name from its own roster in
// the prompt. Who answers is decided from the roster that the room seats now, regardless of the roster at the time a message or a reply
// was written: the user message picks the first round, a reply pulls a member into a later round, and the user addresses a member
// directly, each by the handles seated now. A member that left is never addressed, and a member that joined later answers to its
// handle in a message or a reply written before it joined. The settings are the room settings saved before the message of the
// discussion: every member reads the purpose and the notes before the messages, and they decide who takes a message that opens its
// thread and names nobody. Under lead routing the lead first picks who takes it in a routing task of its own, and under automatic
// routing the router call picks, which Route asks the runtime for
func Plan(found room.Room, shot room.Snapshot, limits Limits, rosters [][]room.Member, settings room.Settings) (Decision, error) {
	if shot.Thread == "" || !found.Live() || found.Latest > shot.Through {
		return Decision{Kind: Idle}, nil
	}
	if limits.Rounds < 1 || limits.Messages < 1 {
		return Decision{}, broken("A discussion goes one round and one reply at least, and the settings give it %d rounds and %d replies.",
			limits.Rounds, limits.Messages)
	}
	if err := seats(found.Members, "The room"); err != nil {
		return Decision{}, err
	}
	if err := configured(settings); err != nil {
		return Decision{}, err
	}
	seated, err := follow(found, shot.Events, rosters)
	if err != nil {
		return Decision{}, err
	}
	// The discussion answers the newest user message on its thread in the snapshot
	var source room.Event
	var asked room.Message
	committed := map[string]bool{}
	for _, event := range shot.Events {
		if thread, ok := threadOf(event); ok && thread != shot.Thread {
			return Decision{}, broken("The index returned the thread %s with an event from the thread %s.", shot.Thread, thread)
		}
		if event.Seq > shot.Through {
			return Decision{}, broken("The index returned the event %d, past its read position %d.", event.Seq, shot.Through)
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
		return Decision{}, broken("The index returned the thread %s without a user message.", shot.Thread)
	case source.Seq <= shot.Stopped:
		return Decision{}, broken("The index returned the discussion %s, which a room stop already ended.", source.ID)
	}
	notes := contextLines(settings)
	opened, early, err := open(found, shot, source, asked, settings, notes)
	if err != nil {
		return Decision{}, err
	}
	if early != nil {
		return *early, nil
	}
	// The thread messages are the user messages and the replies that settled their turns. The discussion keeps its own replies, how each
	// of its replies ended, and the continues it was given. The routing task of the lead is no reply of the discussion, so a lead that
	// gave the message to itself still answers it
	var thread, replies []room.Event
	ended := map[place]bool{}
	continues, continued := 0, int64(0)
	for _, event := range shot.Events {
		if at, ok := coordinatesOf(event.Payload); ok && at.Discussion == source.ID {
			if parsed, _ := parseTurn(at.Turn); parsed.source != source.Seq {
				return Decision{}, broken("The log has a reply to the discussion %s, but its turn points to another message.", source.ID)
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
			if at, _ := coordinatesOf(said); at.Discussion == source.ID && at.Task != opened.task {
				ended[place{round: at.Round, member: at.Member}] = true
			}
		case room.Continuation:
			if said.Discussion == source.ID {
				continues, continued = continues+1, event.Seq
			}
		}
	}
	if continues > room.MaxContinues {
		return Decision{}, broken("The log continues the discussion %s %d times, over the limit of %d.", source.ID, continues,
			room.MaxContinues)
	}
	// Each Continue gives the discussion its rounds and its replies once more
	rounds, messages := scaled(limits.Rounds, continues+1), scaled(limits.Messages, continues+1)
	// rest writes the room.activity event that ends the discussion from the reserve, like the host events about the replies before it,
	// so a room filled by its last replies still records the end of their discussion
	rest := func(status, reason string) (Decision, error) {
		return Decision{Kind: Rest, Draft: room.Draft{Binding: found.Binding(), ID: activityID(source.ID, reason, continues),
			Payload: room.Activity{Discussion: source.ID, Thread: shot.Thread, Status: status, Reason: reason}, After: shot.Through,
			Fenced: true, Reserve: true}}, nil
	}
	if len(replies) >= messages {
		return rest(room.ActivityBounded, mostMessages)
	}
	// A continued discussion resumes at the round after the last round with a reply posted before the newest continue. Every member
	// answers at that round when no reply addressed anyone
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
			responders = opened.members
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
			// Whether the user addressed the member directly is read against the roster that the room seats now
			ask := mayPass
			switch {
			case round == 0 && opened.lead != nil && member.ID != opened.lead.ID:
				ask = fmt.Sprintf(assignedAsk, opened.lead.Handle)
			case round == 0 && opened.routed:
				ask = routedAsk
			case jobOf(source) != "" && direct(found.Members, asked, member, round):
				ask = fmt.Sprintf(jobAsk, jobOf(source))
			case direct(found.Members, asked, member, round):
				ask = mustAnswer
			}
			return admit(found, shot.Thread, source, seated, member, index, round, watermark, window, files, ask, notes)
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

// scaled returns the limit times the count, capped at the largest int
func scaled(limit, times int) int {
	if limit > math.MaxInt/times {
		return math.MaxInt
	}
	return limit * times
}

// rotate returns the members in the order they answer in the round, rotated by the round so that each round starts with a different
// member
func rotate(members []room.Member, round int) []room.Member {
	if len(members) == 0 {
		return nil
	}
	shift := round % len(members)
	return append(slices.Clone(members[shift:]), members[:shift]...)
}

// hand returns the thread messages that the member gets for its next reply, with the files in them that are for the member. It starts
// after the watermark and takes as many messages as one reply allows. When those stop short of the message that the discussion answers,
// it starts right before that message instead, so a reply always answers its message
func hand(thread []room.Event, watermark, source int64, member room.Member) ([]room.Event, []room.Bound) {
	window, files := delta(thread, watermark, member)
	if n := len(window); n > 0 && window[n-1].Seq < source {
		return delta(thread, source-1, member)
	}
	return window, files
}

// delta returns the thread messages after the seq, oldest first, and the files in them that are for the member, each file once. It stops
// before the first message that would pass the input event, file or byte limit for one reply
func delta(thread []room.Event, after int64, member room.Member) ([]room.Event, []room.Bound) {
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

// sharedWith returns the files in a thread message that are for the member, each with its event id: every file in a user message, and
// the files in a reply from another member when the reply lists the member among its recipients or has an empty recipient list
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

// admit returns the decision that admits the member reply at its place in the round, with the window messages and the files in them for
// the member. The seated map gives the roster for each message seq, which picks the name for every reply author in the prompt. The ask
// closes the prompt, and the notes, the room purpose and notes, open it
func admit(found room.Room, thread string, source room.Event, seated map[int64][]room.Member, member room.Member, index, round int,
	watermark int64, window []room.Event, files []room.Bound, ask string, notes []string) (Decision, error) {
	text, err := prompt(member, window, seated, ask, notes)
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

// configured refuses room settings the store never saves: a routing mode a room does not have, and a lead under any routing but lead
// routing or none under it
func configured(settings room.Settings) error {
	switch {
	case settings.Routing != room.RoutingEveryone && settings.Routing != room.RoutingLead && settings.Routing != room.RoutingAuto:
		return broken("The room settings route messages by %q, which is no routing a room has.", settings.Routing)
	case (settings.Routing == room.RoutingLead) != (settings.Lead != ""):
		return broken("The room settings name a lead under lead routing alone, and always under it.")
	}
	return nil
}

// open returns who answers the first round of the discussion. A message that addresses members by the handles seated now, or every
// member with @all or @everyone, goes to them, as does a message on a thread that held messages before it. A message that opens its
// thread and names nobody goes to every member seated now, unless the settings route it: under automatic routing to the members the
// router call picked, and under lead routing to the members the lead picked, the lead alone when it named nobody it could pick. A
// decision comes back in place of the members while the pick is still to come: Route asks the runtime for the router call, and Admit
// queues the routing task of the lead, the same task again until it ended
func open(found room.Room, shot room.Snapshot, source room.Event, asked room.Message, settings room.Settings, notes []string) (opener,
	*Decision, error) {
	// A scheduled job's notice starts no round, and its post goes to the members it names alone, never to the lead or the router call
	switch Scheduled(source.Actor) {
	case ScheduledNotice:
		return opener{}, nil, nil
	case ScheduledPost:
		return opener{members: addressed([]string{asked.Text}, found.Members, false)}, nil, nil
	}
	first := opener{members: addressed([]string{asked.Text}, found.Members, true)}
	if !opens(found, source, asked, shot.Events) {
		return first, nil, nil
	}
	switch settings.Routing {
	case room.RoutingAuto:
		for _, event := range shot.Events {
			said, ok := event.Payload.(room.Routed)
			if !ok || said.Discussion != source.ID {
				continue
			}
			if said.Everyone {
				return first, nil, nil
			}
			picked := seatedOf(found.Members, said.Members)
			return opener{members: picked, routed: len(picked) < len(found.Members)}, nil, nil
		}
		return opener{}, &Decision{Kind: Route, Draft: room.Draft{Binding: found.Binding(), ID: routedID(source.ID), Payload: room.Routed{
			Discussion: source.ID, Thread: asked.Thread, Members: []string{}, Everyone: true, Fallback: true}, After: shot.Through,
			Fenced: true}}, nil
	case room.RoutingLead:
		lead, seated := found.Member(settings.Lead)
		if !seated {
			return first, nil, nil
		}
		identity, work, err := routingTask(found, source, asked, lead, notes)
		if err != nil {
			return opener{}, nil, err
		}
		picked, decided := assignedTo(found, lead, shot.Events, source.ID, identity.Task)
		if !decided {
			return opener{}, &Decision{Kind: Admit, Identity: identity, Work: work}, nil
		}
		return opener{members: picked, lead: &lead, task: identity.Task}, nil, nil
	}
	return first, nil, nil
}

// opens reports whether the settings decide who takes the user message: it addresses no member seated now by handle and neither @all
// nor @everyone, and no message of the user or reply of a member came before it on its thread
func opens(found room.Room, source room.Event, asked room.Message, events []room.Event) bool {
	if len(addressed([]string{asked.Text}, found.Members, false)) > 0 {
		return false
	}
	for _, event := range events {
		if event.Seq >= source.Seq {
			continue
		}
		switch said := event.Payload.(type) {
		case room.Message:
			if said.Thread == asked.Thread {
				return false
			}
		case room.Reply:
			if said.Thread == asked.Thread {
				return false
			}
		}
	}
	return true
}

// seatedOf returns the members on the roster whose ids are among the ids, in seat order
func seatedOf(roster []room.Member, ids []string) []room.Member {
	var out []room.Member
	for _, member := range roster {
		if slices.Contains(ids, member.ID) {
			out = append(out, member)
		}
	}
	return out
}

// assignedTo returns the members the lead gave the message of the discussion to, in seat order among the members seated now, once the
// log holds the room.assignment of its routing task. The lead alone takes the message once the routing task ended in the log without
// one, as a routing task let go of or stopped ends. false while the routing task has not ended: one put off waits for the user to have
// it tried again or let go
func assignedTo(found room.Room, lead room.Member, events []room.Event, discussion, task string) ([]room.Member, bool) {
	for _, event := range events {
		if said, ok := event.Payload.(room.Assignment); ok && said.Discussion == discussion {
			return seatedOf(found.Members, said.Members), true
		}
	}
	for _, event := range events {
		switch said := event.Payload.(type) {
		case room.Settlement, room.Failure, room.Cancellation:
			if at, _ := coordinatesOf(said); at.Task == task {
				return []room.Member{lead}, true
			}
		}
	}
	return nil, false
}

// routingTask returns the task in which the lead picks who takes a message that names nobody: the lead's reply at the first place of the
// first round, read through the event before the message, as it is handed the message alone and never answers it. Its id leaves its
// prompt out, so a rename of the room or a member after it ran still finds how it ended
func routingTask(found room.Room, source room.Event, asked room.Message, lead room.Member, notes []string) (room.Identity, room.Work,
	error) {
	text, err := routingPrompt(found, lead, asked, notes)
	if err != nil {
		return room.Identity{}, room.Work{}, err
	}
	seen := source.Seq - 1
	identity := room.Identity{Room: found.ID, Thread: asked.Thread, Turn: turnID(source.Seq, 0, 0, seen, lead)}
	work := room.Work{Member: lead.ID, Discussion: source.ID, Source: source.Seq, Prompt: text, Input: room.Input{Watermark: seen}, Seen: seen,
		Routing: true}
	if identity.Task, err = taskID(identity, work); err != nil {
		return room.Identity{}, room.Work{}, err
	}
	return identity, work, nil
}

// assigned returns the room.assignment that the routing task of a lead records ahead of how it ended: the members the lead's answer
// names, or the lead alone with the fallback set when it named nobody seated, and when the routing task failed. A routing task that was
// stopped or put off records none: once it ended the lead takes the message alone, and one put off waits for the user
func assigned(found room.Room, task room.Task, status, text string) []room.Draft {
	if status != room.Settled && status != room.Failed {
		return nil
	}
	var chosen []string
	if status == room.Settled {
		chosen = assignment(text, found.Members)
	}
	fallback := len(chosen) == 0
	if fallback {
		chosen = []string{task.Work.Member}
	}
	return []room.Draft{{Binding: found.Binding(), ID: assignedID(task.Task), Reserve: true, Payload: room.Assignment{
		Discussion: task.Work.Discussion, Thread: task.Thread, Task: task.Task, Lead: task.Work.Member, Members: chosen, Fallback: fallback}}}
}

// assignment returns the ids of the members the lead's answer picks, in seat order among the members seated now: the list under assign
// in the first JSON object of the answer that has that key, each handle with or without its @ and in any case. A lead often writes the
// object among words with braces of their own, so each brace in the answer is tried in turn. None when no object has the key, when its
// value is no list, or when the list names nobody seated
func assignment(text string, members []room.Member) []string {
	for at := strings.IndexByte(text, '{'); at >= 0; {
		var value any
		if json.NewDecoder(strings.NewReader(text[at:])).Decode(&value) == nil {
			if object, ok := value.(map[string]any); ok {
				if picked, has := object["assign"]; has {
					return picks(picked, members)
				}
			}
		}
		next := strings.IndexByte(text[at+1:], '{')
		if next < 0 {
			break
		}
		at += next + 1
	}
	return nil
}

// picks returns the ids of the members a list of handles names, in seat order, each handle with or without its @ and in any case. None
// for a value that is no list
func picks(picked any, members []room.Member) []string {
	list, ok := picked.([]any)
	if !ok {
		return nil
	}
	handles := map[string]bool{}
	for _, item := range list {
		if handle, ok := item.(string); ok {
			handles[strings.ToLower(strings.TrimLeft(strings.TrimSpace(handle), "@"))] = true
		}
	}
	var out []string
	for _, member := range members {
		if handles[strings.ToLower(member.Handle)] {
			out = append(out, member.ID)
		}
	}
	return out
}

// Routing returns the room.routed event that a Route decision asked for, with the pick of the router call: the members it named that the
// room seats, in seat order, or every member for a call that gave the message to every member. A call that failed or gave no valid pick,
// and one that named nobody the room seats, gives the message to every member with the fallback set
func Routing(found room.Room, asked room.Draft, picked []string, answered bool) room.Draft {
	said, _ := asked.Payload.(room.Routed)
	members := seatedOf(found.Members, picked)
	said.Members, said.Everyone, said.Fallback = []string{}, true, !answered || len(picked) > 0 && len(members) == 0
	if len(members) > 0 {
		said.Members, said.Everyone = make([]string, len(members)), false
		for i, member := range members {
			said.Members[i] = member.ID
		}
	}
	asked.Payload = said
	return asked
}

// Picked reads the answer of the router call: exactly one JSON object with the one key members, which holds the word everyone or a list
// of the handles it picks, each with or without its @ and in any case, none twice and each one seated. An answer in a code block is read
// inside it. The ids of the members picked, none for every member, and false for any other answer
func Picked(text string, members []room.Member) ([]string, bool) {
	raw := strings.TrimSpace(text)
	if strings.HasPrefix(raw, "```") {
		raw = strings.TrimSpace(strings.TrimPrefix(strings.Trim(raw, "`"), "json"))
	}
	var answer map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &answer); err != nil || len(answer) != 1 {
		return nil, false
	}
	picked, ok := answer["members"]
	if !ok {
		return nil, false
	}
	var word string
	if json.Unmarshal(picked, &word) == nil {
		return nil, word == "everyone"
	}
	var handles []string
	if json.Unmarshal(picked, &handles) != nil || len(handles) == 0 {
		return nil, false
	}
	ids := make(map[string]string, len(members))
	for _, member := range members {
		ids[strings.ToLower(member.Handle)] = member.ID
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(handles))
	for _, handle := range handles {
		key := strings.ToLower(strings.TrimLeft(strings.TrimSpace(handle), "@"))
		id, seated := ids[key]
		if !seated || seen[key] {
			return nil, false
		}
		seen[key] = true
		out = append(out, id)
	}
	return out, true
}

// routedFormed refuses a room.routed event that is not in the form the host writes it, judged under the roster that the room seated when
// it was written: under the id of its discussion, for a message of the room, giving the message either to every member or to members
// seated then, each named once, and set as a fallback only when it gives the message to every member
func routedFormed(roster []room.Member, event room.Event, said room.Routed) error {
	switch {
	case !messageShape.MatchString(said.Discussion) || !shaped(said.Thread) || event.ID != routedID(said.Discussion):
		return broken("The log routes a message under an id no pick of the router is written under.")
	case said.Everyone == (len(said.Members) > 0) || said.Fallback && !said.Everyone:
		return broken("The log routes the message %s both to every member and to some, or to nobody.", said.Discussion)
	}
	if id, bad := unseated(roster, said.Members); bad {
		return broken("The log routes the message %s to %s, who was not seated in the room when it was routed, or names it twice.",
			said.Discussion, id)
	}
	return nil
}

// assignedFormed refuses a room.assignment event that is not in the form the policy writes it, judged under the roster that the room
// seated when it was written: under the id of its routing task, for a message of the room, by a lead seated then, giving the message to
// members seated then, each named once
func assignedFormed(roster []room.Member, event room.Event, said room.Assignment) error {
	switch {
	case !messageShape.MatchString(said.Discussion) || !shaped(said.Thread) || !taskShape.MatchString(said.Task) ||
		event.ID != assignedID(said.Task):
		return broken("The log has a pick of a lead under an id no pick of a lead is written under.")
	case len(said.Members) == 0:
		return broken("The log has a pick of a lead that gives the message %s to nobody.", said.Discussion)
	}
	if _, ok := seatOf(roster, said.Lead); !ok {
		return broken("The log has a pick of %s, who was not seated in the room when it picked.", said.Lead)
	}
	if id, bad := unseated(roster, said.Members); bad {
		return broken("The log has a pick of a lead that names %s, who was not seated in the room then, or names it twice.", id)
	}
	return nil
}

// unseated returns the first id the roster does not seat or that comes twice, and false when the roster seats every id once
func unseated(roster []room.Member, ids []string) (string, bool) {
	seen := map[string]bool{}
	for _, id := range ids {
		if _, ok := seatOf(roster, id); !ok || seen[id] {
			return id, true
		}
		seen[id] = true
	}
	return "", false
}

// Id of the event that records whom the router call gave the message of the discussion to: droute:<discussion>
func routedID(discussion string) string {
	return "droute:" + discussion
}

// Id of the event that records whom the lead gave the message to in the routing task: dassign:<digest>
func assignedID(task string) string {
	return "dassign:" + taskDigest(task)
}
