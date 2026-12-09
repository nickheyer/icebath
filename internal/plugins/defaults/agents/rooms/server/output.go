package server

import (
	"cmp"
	"fmt"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// when returns the time the way the /rooms lines give it: to the minute, in the local time zone
func when(at time.Time) string {
	return at.Local().Format("2006-01-02 15:04")
}

// clause returns text that goes inside a sentence: on one line, without a period at its end
func clause(text string) string {
	return strings.TrimSuffix(strs.Line(text), ".")
}

// named returns what a user reads for the member: its name, otherwise its handle, otherwise its id
func named(member room.Member) string {
	return cmp.Or(member.Name, member.Handle, member.ID)
}

// memberOf returns what a user reads for the member with the id that the room seats now, and the id itself for a member that the room
// does not seat
func memberOf(found room.Room, id string) string {
	if member, ok := found.Member(id); ok {
		return named(member)
	}
	return id
}

// handleOf returns the handle for the member with the id that the room seats now, and the id itself for a member that the room does not
// seat
func handleOf(found room.Room, id string) string {
	if member, ok := found.Member(id); ok {
		return member.Handle
	}
	return id
}

// asked returns what the approval is about, to go inside a sentence: the command that would run, otherwise the prompt heading, and
// empty when the approval has neither
func asked(ask room.Ask) string {
	return cmp.Or(clause(ask.Command), clause(ask.Title))
}

// stops returns how many replies a stop reached as a sentence, with the given words after stopped
func stops(n int, with string) string {
	if n == 0 {
		return "No reply was running or waiting."
	}
	return strs.Agreeing(n, "reply", "was", "were") + " stopped" + with + "."
}

// glance returns the Rooms screen summary for the room work: disbanded, hosted elsewhere, stalled, working, blocked, and how many things
// wait on the user. It is empty when the room is idle
func glance(state State) string {
	var parts []string
	if !state.Room.Live() {
		parts = append(parts, "disbanded")
	}
	if !state.Here {
		parts = append(parts, "hosted by another icebath")
	}
	if state.Stall.Stalled {
		parts = append(parts, "stalled")
	}
	if state.Working() {
		parts = append(parts, "working")
	}
	if state.Blocked() {
		parts = append(parts, "blocked")
	}
	if n := state.Waiting(); n > 0 {
		parts = append(parts, fmt.Sprintf("%d waiting", n))
	}
	return strings.Join(parts, ", ")
}

// roster returns the answer to /rooms list: each room with its name, id, members and work summary, then how to read one room
func roster(states []State, more, all bool) string {
	if len(states) == 0 {
		if all {
			return "There are no rooms, and no disbanded room whose log is kept."
		}
		return "No rooms yet."
	}
	lines := []string{"Rooms, the one that changed last first:"}
	for _, state := range states {
		members := make([]string, len(state.Room.Members))
		for i, member := range state.Room.Members {
			members[i] = named(member)
		}
		line := fmt.Sprintf("• %s  %s  %s", state.Room.Name, state.Room.ID, strs.And(members))
		if standing := glance(state); standing != "" {
			line += " — " + standing
		}
		lines = append(lines, line)
	}
	if more {
		lines = append(lines, "Not all rooms fit in one answer. The Rooms screen in the terminal app lists all rooms.")
	}
	return strings.Join(append(lines, "/rooms show <room> shows a room's status."), "\n")
}

// welcomed returns the answer to /rooms new: the room made, or the room that was there already, its id, the members it seats, and how
// to write to it
func welcomed(made room.Room, fresh bool) string {
	said := "Created " + made.Name + "."
	if !fresh {
		said = made.Name + " is there already."
	}
	seats := make([]string, len(made.Members))
	for i, member := range made.Members {
		seats[i] = fmt.Sprintf("%s @%s", named(member), member.Handle)
	}
	return fmt.Sprintf("%s Its id is %s, and it seats %s. /rooms send %s <text> posts a message to it.", said, made.ID, strs.And(seats),
		made.ID)
}

// described returns the answer to /rooms show: the room name and id, its members, when it was made and changed, then each reply in
// progress and each request that waits on the user with the commands that answer it, the preparation stall, and the paused discussion
func described(state State) string {
	found := state.Room
	lines := []string{found.Name + "  " + found.ID, "Members:"}
	for _, member := range found.Members {
		if member.Peer == nil {
			lines = append(lines, fmt.Sprintf("  %s  @%s  profile %s", named(member), member.Handle, member.Profile))
			continue
		}
		line := fmt.Sprintf("  %s  @%s  %s of %s", named(member), member.Handle, cmp.Or(member.Peer.Profile, "the server's own profile"),
			cmp.Or(member.Peer.Name, member.Peer.Installation))
		if kept, ok := state.Links[member.ID]; ok {
			switch kept.Status {
			case room.LinkUnavailable:
				line += fmt.Sprintf(", can't be reached: %s", clause(kept.Error))
			case room.LinkReauthorize:
				line += fmt.Sprintf(", has to be seated again: %s", clause(kept.Error))
			}
		}
		lines = append(lines, line)
	}
	lines = append(lines, fmt.Sprintf("Made %s, last changed %s, %s in its log.", when(found.Created), when(found.Updated),
		strs.Count(int(found.Latest), "event")))
	if copied := state.Replica; copied != nil {
		synced := "It did not sync yet."
		if !copied.Synced.IsZero() {
			synced = "It last synced " + when(copied.Synced) + "."
		}
		lines = append(lines, fmt.Sprintf("A copy from %s, shared through the profile %s. %s", copied.Label, copied.Profile, synced))
		if state.Queued > 0 {
			lines = append(lines, fmt.Sprintf("%s queued for %s, made there at the next sync.", strs.Agreeing(state.Queued, "change", "is",
				"are"), copied.Label))
		}
	}
	for _, share := range state.Shares {
		line := fmt.Sprintf("Shared with %s through the profile %s, which has %s.", share.Peer, share.Profile, strs.Count(int(share.Pushed),
			"event"))
		switch {
		case share.Removing:
			line = fmt.Sprintf("Being unshared from %s through the profile %s, which drops its copy at the next sync.", share.Peer, share.Profile)
		case share.Error != "":
			line += " Its last sync failed: " + clause(share.Error) + "."
		}
		lines = append(lines, line)
	}
	if !found.Live() {
		return strings.Join(append(lines, "Disbanded "+when(found.Disbanded)+"."), "\n")
	}
	if !state.Here && state.Replica == nil {
		lines = append(lines, "Another icebath hosts it, so its replies run there.")
	}
	before := len(lines)
	for _, task := range state.Tasks {
		lines = append(lines, "• "+progress(found, task))
	}
	for _, ask := range state.Asks {
		lines = append(lines, "• "+awaited(found, ask))
	}
	if state.Stall.Stalled {
		lines = append(lines, fmt.Sprintf("• The members could not be given their replies: %s. /rooms retry %s tries again.",
			clause(state.Stall.Error), found.ID))
	}
	if state.Pause.Paused {
		lines = append(lines, "• "+paused(found, state.Pause))
	}
	if len(lines) == before {
		lines = append(lines, "Nothing is running.")
	}
	return strings.Join(lines, "\n")
}

// progress returns the Rooms screen line for a reply that is not over, with the commands that answer a reply that waits on the user
func progress(found room.Room, task room.Task) string {
	who, handle := memberOf(found, task.Work.Member), handleOf(found, task.Work.Member)
	switch task.Status {
	case room.Queued:
		return who + " waits to answer."
	case room.Running:
		return who + " is answering."
	case room.Stopping:
		return who + " is being stopped."
	case room.Indeterminate:
		return fmt.Sprintf("It is unknown whether %s answered. /rooms discard %s %s discards the reply.", who, found.ID, handle)
	case room.Deferred:
		why := ""
		if task.Result != nil && task.Result.Reason != "" {
			why = " (" + clause(task.Result.Reason) + ")"
		}
		return fmt.Sprintf("%s will answer later%s. /rooms retry %s %s tries again, /rooms discard %s %s discards it.", who, why, found.ID,
			handle, found.ID, handle)
	}
	return fmt.Sprintf("The reply from %s is %s.", who, task.Status)
}

// awaited returns the line for an approval request from a reply, with the commands that answer it, or for an answer that the reply did
// not take up yet
func awaited(found room.Room, ask room.Ask) string {
	who, handle := memberOf(found, ask.Member), handleOf(found, ask.Member)
	if ask.Choice != "" {
		return fmt.Sprintf("%s was answered %s, which its reply takes up next.", who, ask.Choice)
	}
	said := who + " waits on your approval."
	switch {
	case ask.Command != "":
		said = fmt.Sprintf("%s asks to run %s.", who, clause(ask.Command))
	case ask.Title != "":
		said = fmt.Sprintf("%s asks: %s.", who, clause(ask.Title))
	}
	if !ask.Deadline.IsZero() {
		said += " It stops waiting at " + when(ask.Deadline) + "."
	}
	return fmt.Sprintf("%s /rooms approve %s %s or /rooms deny %s %s answers it.", said, found.ID, handle, found.ID, handle)
}

// paused returns the line for the paused discussion, with the continues left and the command that continues it
func paused(found room.Room, pause room.Pause) string {
	left := room.MaxContinues - pause.Grants
	if left <= 0 {
		return "The discussion paused and has reached its continue limit."
	}
	return fmt.Sprintf("The discussion paused. Continue resumes it, and %s left out of %d: /rooms continue %s.",
		strs.Agreeing(left, "time", "is", "are"), room.MaxContinues, found.ID)
}

// chronicle returns the answer to /rooms log: the events read, oldest first, each on its own line with its seq and time. Every member
// is named by the roster that the room seated when the event was written, which the read works out from the current roster and the
// roster edits in the read
func chronicle(found room.Room, page room.Page) string {
	if len(page.Events) == 0 {
		return "The log for " + found.Name + " has no events."
	}
	last := page.Events[len(page.Events)-1].Seq
	lines := []string{fmt.Sprintf("%s, events %d to %d of %d:", found.Name, page.Events[0].Seq, last, page.Latest)}
	rosters, members := seen(found, page.Events), known(found, page.Events)
	for i, event := range page.Events {
		if said, shown := happened(event, cast{roster: rosters[i], known: members}); shown {
			lines = append(lines, fmt.Sprintf("#%d %s  %s", event.Seq, when(event.At), said))
		}
	}
	if page.More {
		lines = append(lines, fmt.Sprintf("The events after #%d did not fit in one read. A smaller count tells the newest, such as "+
			"/rooms log %s 5.", last, found.ID))
	}
	return strings.Join(lines, "\n")
}

// seen returns the roster for each event in the read: the current roster, carried back through every roster edit in the read from the
// newest event to the oldest. A roster edit event itself gets the roster that it made
func seen(found room.Room, events []room.Event) [][]room.Member {
	out := make([][]room.Member, len(events))
	roster := found.Members
	for i := len(events) - 1; i >= 0; i-- {
		out[i] = roster
		if edit, ok := events[i].Payload.(room.Membership); ok {
			roster = edit.Previous
		}
	}
	return out
}

// known returns by id every member that the room seats now or that a roster edit in the read lists. A member id never moves to another
// member, so a member that left the room after the read ends keeps its name through any roster that lists it
func known(found room.Room, events []room.Event) map[string]room.Member {
	out := map[string]room.Member{}
	for _, event := range events {
		edit, ok := event.Payload.(room.Membership)
		if !ok {
			continue
		}
		for _, member := range edit.Previous {
			out[member.ID] = member
		}
		for _, member := range edit.Members {
			out[member.ID] = member
		}
	}
	for _, member := range found.Members {
		out[member.ID] = member
	}
	return out
}

// cast picks the member names in one log line: from the roster that the room seated when the event was written, then from every member
// that the read knows
type cast struct {
	roster []room.Member
	known  map[string]room.Member
}

// seat returns the seat for the member with the id: on the event roster, otherwise among the members that the read knows
func (s cast) seat(id string) (room.Member, bool) {
	for _, member := range s.roster {
		if member.ID == id {
			return member, true
		}
	}
	member, ok := s.known[id]
	return member, ok
}

// name returns what a user reads for the member with the id, and the id itself for a member that no roster in the read lists
func (s cast) name(id string) string {
	if member, ok := s.seat(id); ok {
		return named(member)
	}
	return id
}

// spoken returns the text of a message the way a log line gives it, with its later lines set in under the first, then the files it
// carries and the members they are for
func spoken(seated cast, text string, files []room.File, to []string) string {
	said := strings.ReplaceAll(strings.TrimSpace(text), "\n", "\n    ")
	if len(files) == 0 {
		return said
	}
	listed := make([]string, len(files))
	for i, file := range files {
		listed[i] = file.Name
	}
	carried := strs.Count(len(files), "file") + ": " + strs.And(listed)
	if len(to) > 0 {
		members := make([]string, len(to))
		for i, id := range to {
			members[i] = seated.name(id)
		}
		carried += ", for " + strs.And(members)
	}
	if said == "" {
		return "[" + carried + "]"
	}
	return said + " [" + carried + "]"
}

// happened returns the Rooms screen line for one log event, with every member named through the cast. It reports false when a discussion
// came to rest after every member was heard, because the log shows that as nothing
func happened(event room.Event, seated cast) (string, bool) {
	switch said := event.Payload.(type) {
	case room.Message:
		return cmp.Or(event.Actor.Name, event.Actor.Profile, "you") + ": " + spoken(seated, said.Text, said.Files, nil), true
	case room.Reply:
		who := seated.name(said.Member)
		if _, ok := seated.seat(said.Member); !ok {
			who = cmp.Or(strs.Line(event.Actor.Name), who)
		}
		return who + ": " + spoken(seated, said.Text, said.Files, said.To), true
	case room.Start:
		if said.Generation > 1 {
			return fmt.Sprintf("%s began the reply again, the %s try.", seated.name(said.Member), strs.Place(int(said.Generation))), true
		}
		return seated.name(said.Member) + " began a reply.", true
	case room.Settlement:
		if said.Passed {
			return seated.name(said.Member) + " passed.", true
		}
		return seated.name(said.Member) + " answered.", true
	case room.Failure:
		return fmt.Sprintf("%s could not answer: %s.", seated.name(said.Member), clause(said.Error)), true
	case room.Cancellation:
		return seated.name(said.Member) + " was stopped.", true
	case room.Deferral:
		return fmt.Sprintf("%s will answer later (%s).", seated.name(said.Member), clause(said.Reason)), true
	case room.Creation:
		names := make([]string, len(said.Members))
		for i, id := range said.Members {
			names[i] = seated.name(id)
		}
		return fmt.Sprintf("The room was made as %s, seating %s.", said.Name, strs.And(names)), true
	case room.Renaming:
		return "Renamed to " + said.Name + ".", true
	case room.Disbanding:
		return "The room was disbanded.", true
	case room.Settings:
		return configured(seated, said), true
	case room.Membership:
		return reseated(said), true
	case room.Halt:
		return "The work in the room was stopped.", true
	case room.Activity:
		if said.Status != room.ActivityBounded {
			return "", false
		}
		return "The discussion paused. Use Continue to resume it.", true
	case room.Continuation:
		return fmt.Sprintf("The discussion was continued for the %s time out of %d.", strs.Place(said.Grant), room.MaxContinues), true
	case room.Outage:
		return "The members could not be given their replies: " + clause(said.Error) + ".", true
	case room.Claim:
		if said.Promoted {
			text := fmt.Sprintf("The room was continued at %s from the copy it kept, as %s hosted it no more", said.Authority, said.Previous)
			if why := clause(said.Reason); why != "" {
				text += ": " + why
			}
			return text + ".", true
		}
		return fmt.Sprintf("%s hosts the room from this point, at epoch %d, taken over from %s.", said.Authority, said.Epoch, said.Previous), true
	case room.Loss:
		return fmt.Sprintf("%s took the room over from %s, which hosts it no more.", said.Authority, said.Previous), true
	case room.Routed:
		switch {
		case said.Fallback:
			return "The room could not pick who answers the message, so every member answers it.", true
		case said.Everyone:
			return "The room gave the message to every member.", true
		}
		names := make([]string, len(said.Members))
		for i, id := range said.Members {
			names[i] = seated.name(id)
		}
		return "The room gave the message to " + strs.And(names) + ".", true
	case room.Assignment:
		if said.Fallback {
			return "The lead, " + seated.name(said.Lead) + ", takes the message itself.", true
		}
		names := make([]string, len(said.Members))
		for i, id := range said.Members {
			names[i] = seated.name(id)
		}
		return "The lead, " + seated.name(said.Lead) + ", gave the message to " + strs.And(names) + ".", true
	}
	// Every payload kind in the room package has its own case above
	return "", false
}

// configured returns the line for saved room settings: who answers each message, the purpose, and the notes with their lines set in
// under the sentence
func configured(seated cast, said room.Settings) string {
	routing := "every member answers each message"
	switch said.Routing {
	case room.RoutingLead:
		routing = fmt.Sprintf("the lead, %s, gives each message to the members who answer it", seated.name(said.Lead))
	case room.RoutingAuto:
		routing = "the room picks the members who answer each message"
	}
	purpose := "no purpose is set"
	if text := clause(said.Purpose); text != "" {
		purpose = "the purpose is \"" + text + "\""
	}
	line := "The room settings changed: " + strs.And([]string{routing, purpose}) + "."
	if notes := strings.TrimSpace(said.Notes); notes != "" {
		return line + " The notes say:\n    " + strings.ReplaceAll(notes, "\n", "\n    ")
	}
	return line + " The room has no notes."
}

// reseated returns the line for a roster edit: the members who joined and the members who left, or the new seat order when the edit
// only reordered the seats
func reseated(said room.Membership) string {
	before, after := map[string]bool{}, map[string]bool{}
	for _, member := range said.Previous {
		before[member.ID] = true
	}
	var joined, left []string
	for _, member := range said.Members {
		after[member.ID] = true
		if !before[member.ID] {
			joined = append(joined, named(member))
		}
	}
	for _, member := range said.Previous {
		if !after[member.ID] {
			left = append(left, named(member))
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
		seats := make([]string, len(said.Members))
		for i, member := range said.Members {
			seats[i] = named(member)
		}
		return "The members were reordered: " + strs.And(seats) + "."
	}
	return "The members changed: " + strs.And(changes) + "."
}
