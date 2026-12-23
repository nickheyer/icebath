package policy

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// Discussion activity reasons recorded in room.Activity.
const (
	// silentRound ends a discussion after a round with no posted replies.
	silentRound = "silent_round"
	// mostRounds and mostMessages pause a discussion when it reaches its round or message limit.
	mostRounds   = "max_rounds"
	mostMessages = "max_messages"
)

// Route requests automatic message routing for a discussion, returning a fenced room.routed draft.
const Route = "route"

// Scheduled job message actor prefixes and classified post types.
const (
	PostPrefix      = "cron:"
	NoticePrefix    = "cron-notice:"
	ScheduledPost   = "post"
	ScheduledNotice = "notice"
)

// Scheduled returns ScheduledNotice or ScheduledPost for scheduled job messages, or "" for user messages.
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

// opener stores the first-round responders and routing metadata.
type opener struct {
	members []room.Member
	// Lead member and its routing task, or nil when not lead-routed.
	lead *room.Member
	task string
	// True when automatic routing selected a subset of members.
	routed bool
}

// place identifies a member turn by round and member ID.
type place struct {
	round  int
	member string
}

// Plan decides the next room action from snapshot, validating each event against its corresponding roster in rosters.
// Responder selection uses the current room roster, while reply formatting preserves the historical handle and name of each author.
func Plan(found room.Room, shot room.Snapshot, limits Limits, rosters [][]room.Member, settings room.Settings) (Decision, error) {
	if shot.Thread == "" || !found.Live() || found.Latest > shot.Through {
		return Decision{Kind: Idle}, nil
	}
	if limits.Rounds < 1 || limits.Messages < 1 {
		return Decision{}, broken("A discussion requires at least 1 round and 1 reply, and configured limits allow %d rounds and %d replies.",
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
	// The discussion targets the latest user message on the thread.
	var source room.Event
	var asked room.Message
	committed := map[string]bool{}
	for _, event := range shot.Events {
		if thread, ok := threadOf(event); ok && thread != shot.Thread {
			return Decision{}, broken("The index returned thread %s containing an event from thread %s.", shot.Thread, thread)
		}
		if event.Seq > shot.Through {
			return Decision{}, broken("The index returned event %d past its read position %d.", event.Seq, shot.Through)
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
		return Decision{}, broken("The index returned thread %s without a user message.", shot.Thread)
	case source.Seq <= shot.Stopped:
		return Decision{}, broken("The index returned discussion %s, which was already closed by a room stop.", source.ID)
	}
	notes := contextLines(settings)
	opened, early, err := open(found, shot, source, asked, settings, notes)
	if err != nil {
		return Decision{}, err
	}
	if early != nil {
		return *early, nil
	}
	// Collect thread messages, settled replies for this discussion, terminal turn places, and continuations.
	// Exclude the lead routing task so the lead can still reply if it assigns itself.
	var thread, replies []room.Event
	ended := map[place]bool{}
	continues, continued := 0, int64(0)
	for _, event := range shot.Events {
		if at, ok := coordinatesOf(event.Payload); ok && at.Discussion == source.ID {
			if parsed, _ := parseTurn(at.Turn); parsed.source != source.Seq {
				return Decision{}, broken("The log contains a reply for discussion %s with a turn pointing to another message.", source.ID)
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
		return Decision{}, broken("The log continues discussion %s %d times, exceeding the limit of %d.", source.ID, continues,
			room.MaxContinues)
	}
	// Each continuation multiplies the discussion round and message budgets.
	rounds, messages := scaled(limits.Rounds, continues+1), scaled(limits.Messages, continues+1)
	// rest emits a fenced reserve activity draft so a full room can still close the discussion.
	rest := func(status, reason string) (Decision, error) {
		return Decision{Kind: Rest, Draft: room.Draft{Binding: found.Binding(), ID: activityID(source.ID, reason, continues),
			Payload: room.Activity{Discussion: source.ID, Thread: shot.Thread, Status: status, Reason: reason}, After: shot.Through,
			Fenced: true, Reserve: true}}, nil
	}
	if len(replies) >= messages {
		return rest(room.ActivityBounded, mostMessages)
	}
	// Resume a continued discussion at the round after the last pre-continuation reply, defaulting to all members if unaddressed.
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
			// Evaluate direct mentions against the current roster.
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
	return Decision{}, broken("Discussion %s passed its final round without settling.", source.ID)
}

// scaled multiplies limit by times, saturating at math.MaxInt.
func scaled(limit, times int) int {
	if limit > math.MaxInt/times {
		return math.MaxInt
	}
	return limit * times
}

// rotate shifts members by round so each round starts with a different member.
func rotate(members []room.Member, round int) []room.Member {
	if len(members) == 0 {
		return nil
	}
	shift := round % len(members)
	return append(slices.Clone(members[shift:]), members[:shift]...)
}

// hand selects thread events after watermark up to the reply budget, shifting the window to include source if needed.
func hand(thread []room.Event, watermark, source int64, member room.Member) ([]room.Event, []room.Bound) {
	window, files := delta(thread, watermark, member)
	if n := len(window); n > 0 && window[n-1].Seq < source {
		return delta(thread, source-1, member)
	}
	return window, files
}

// delta collects thread events after after while staying within event, file, and byte limits.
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

// sharedWith returns the files in event visible to member, bound to event.ID.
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

// admit builds an Admit decision with the member prompt, input window, and task ID.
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

// configured validates room routing settings and lead assignment.
func configured(settings room.Settings) error {
	switch {
	case settings.Routing != room.RoutingEveryone && settings.Routing != room.RoutingLead && settings.Routing != room.RoutingAuto:
		return broken("Room settings specify unknown routing mode %q.", settings.Routing)
	case (settings.Routing == room.RoutingLead) != (settings.Lead != ""):
		return broken("Room settings require a lead when and only when routing is set to lead.")
	}
	return nil
}

// open determines first-round responders or returns an early routing decision (Route or Admit) while routing is pending.
func open(found room.Room, shot room.Snapshot, source room.Event, asked room.Message, settings room.Settings, notes []string) (opener,
	*Decision, error) {
	// Scheduled notices trigger no discussion, and scheduled posts go only to mentioned members.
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

// opens reports whether source is an unaddressed thread-opening message subject to room routing.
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

// seatedOf returns members from roster matching ids in roster order.
func seatedOf(roster []room.Member, ids []string) []room.Member {
	var out []room.Member
	for _, member := range roster {
		if slices.Contains(ids, member.ID) {
			out = append(out, member)
		}
	}
	return out
}

// assignedTo returns the lead selected responders for discussion, or the lead alone if the routing task ended without an assignment.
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

// routingTask creates the lead routing task for an unaddressed thread-opening message, excluding its prompt from the task ID.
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

// assigned builds the room.Assignment draft for a completed or failed lead routing task.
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

// assignment extracts member IDs from the "assign" list of the first matching JSON object in text.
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

// picks resolves a list of handle strings to member IDs in roster order.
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

// Routing builds the room.Routed draft from a router response, falling back to everyone on failure or empty match.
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

// Picked parses a router JSON response ({"members": ...}) and resolves handles against members.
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

// routedFormed validates a room.Routed event against the roster active when it was written.
func routedFormed(roster []room.Member, event room.Event, said room.Routed) error {
	switch {
	case !messageShape().MatchString(said.Discussion) || !shaped(said.Thread) || event.ID != routedID(said.Discussion):
		return broken("The log contains a routing event with an invalid ID.")
	case said.Everyone == (len(said.Members) > 0) || said.Fallback && !said.Everyone:
		return broken("The log contains an inconsistent routing event for message %s.", said.Discussion)
	}
	if id, bad := unseated(roster, said.Members); bad {
		return broken("The log routes message %s to %s, who was not seated or was listed twice.", said.Discussion, id)
	}
	return nil
}

// assignedFormed validates a room.Assignment event against the roster active when it was written.
func assignedFormed(roster []room.Member, event room.Event, said room.Assignment) error {
	switch {
	case !messageShape().MatchString(said.Discussion) || !shaped(said.Thread) || !taskShape().MatchString(said.Task) ||
		event.ID != assignedID(said.Task):
		return broken("The log contains a lead assignment event with an invalid ID.")
	case len(said.Members) == 0:
		return broken("The log contains a lead assignment for message %s without any members.", said.Discussion)
	}
	if _, ok := seatOf(roster, said.Lead); !ok {
		return broken("The log contains an assignment from %s, who was not seated at the time.", said.Lead)
	}
	if id, bad := unseated(roster, said.Members); bad {
		return broken("The log contains a lead assignment naming %s, who was not seated or was listed twice.", id)
	}
	return nil
}

// unseated returns the first ID missing from roster or duplicated in ids.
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

// routedID returns the event ID for a room.Routed event (droute:<discussion>).
func routedID(discussion string) string {
	return "droute:" + discussion
}

// assignedID returns the event ID for a room.Assignment event (dassign:<digest>).
func assignedID(task string) string {
	return "dassign:" + taskDigest(task)
}
