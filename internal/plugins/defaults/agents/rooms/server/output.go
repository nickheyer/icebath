package server

import (
	"cmp"
	"fmt"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most characters an answer to /rooms typed in a session or a chat app holds, which one message of a chat app takes
const chatLength = 3800

// The answer as a session or a chat app shows it: at most chatLength characters, its start and its end kept and the cut said between them
func clipped(text string) string {
	return strs.Middle(text, chatLength*3/4, chatLength/4, func(omitted, _ int) string {
		return fmt.Sprintf("\n… (%d characters left out here; the Rooms screen of the terminal app shows the whole answer)\n", omitted)
	})
}

// Time as the lines of /rooms give it, to the minute in the zone of this computer
func when(at time.Time) string {
	return at.Local().Format("2006-01-02 15:04")
}

// Text that goes inside a sentence: on one line, with no period of its own at its end
func clause(text string) string {
	return strings.TrimSuffix(strs.Line(text), ".")
}

// What a person reads for the member: its name, else its handle
func named(member room.Member) string {
	return cmp.Or(member.Name, member.Handle, member.ID)
}

// What a person reads for the member of the id, the id itself for one the room does not seat
func memberOf(found room.Room, id string) string {
	if member, ok := found.Member(id); ok {
		return named(member)
	}
	return id
}

// Handle the member of the id is addressed by in the words of /rooms, the id itself for one the room does not seat
func handleOf(found room.Room, id string) string {
	if member, ok := found.Member(id); ok {
		return member.Handle
	}
	return id
}

// What the approval is about, to go inside a sentence: what would run, else the heading of the prompt; empty for neither
func asked(ask room.Ask) string {
	return cmp.Or(clause(ask.Command), clause(ask.Title))
}

// How many replies a stop reached, as a sentence, with the words given after stopped
func stops(n int, with string) string {
	if n == 0 {
		return "No reply was running or waiting."
	}
	return strs.Agreeing(n, "reply", "was", "were") + " stopped" + with + "."
}

// How the work of a room stands, in the words of the Rooms screen: disbanded, hosted elsewhere, stalled, working, blocked, and how many
// things wait on the person; empty when nothing goes on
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

// What /rooms list answers: each room with its name, its id, its members and how its work stands, then how to read one
func roster(states []State, more, all bool) string {
	if len(states) == 0 {
		if all {
			return "There are no rooms, and no disbanded room whose log is kept."
		}
		return "There are no rooms yet. /rooms new <name> <profile> <profile> makes one."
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
		lines = append(lines, "There are more rooms than one answer lists. The Rooms screen of the terminal app lists every one.")
	}
	return strings.Join(append(lines, "/rooms show <room> tells how a room stands."), "\n")
}

// What /rooms new answers: the room made, or the one that was there already, its id, who it seats, and how to write to it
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

// What /rooms show answers: the room's name and id, its members, when it was made and changed, then each reply going on and each thing
// that waits on the person with the words that answer it, the stall of its preparation, and the discussion that paused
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
		lines = append(lines, fmt.Sprintf("A copy of a room of %s, shared through the profile %s. %s", copied.Label, copied.Profile, synced))
		if state.Queued > 0 {
			lines = append(lines, fmt.Sprintf("%s queued for %s, made there at the next sync.", strs.Agreeing(state.Queued, "change", "is",
				"are"), copied.Label))
		}
	}
	for _, share := range state.Shares {
		line := fmt.Sprintf("Shared with %s of the profile %s, which keeps %s.", share.Peer, share.Profile, strs.Count(int(share.Pushed),
			"event"))
		switch {
		case share.Removing:
			line = fmt.Sprintf("Being unshared from %s of the profile %s, which drops its copy at the next sync.", share.Peer, share.Profile)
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
		lines = append(lines, "Nothing is going on.")
	}
	return strings.Join(lines, "\n")
}

// How a reply not over stands, in the words of the Rooms screen, with the words that answer a reply that waits on the person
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
		return fmt.Sprintf("It is not known whether %s answered. /rooms discard %s %s lets the reply go.", who, found.ID, handle)
	case room.Deferred:
		why := ""
		if task.Result != nil && task.Result.Reason != "" {
			why = " (" + clause(task.Result.Reason) + ")"
		}
		return fmt.Sprintf("%s will answer later%s. /rooms retry %s %s tries again, /rooms discard %s %s lets it go.", who, why, found.ID,
			handle, found.ID, handle)
	}
	return fmt.Sprintf("The reply of %s is %s.", who, task.Status)
}

// An approval a reply waits on, with the words that answer it, or the answer its reply has not taken up yet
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

// The discussion that paused, with how many times it may still go on and the words that let it
func paused(found room.Room, pause room.Pause) string {
	left := room.MaxContinues - pause.Grants
	if left <= 0 {
		return "The discussion paused, and it went on as many times as a discussion may."
	}
	return fmt.Sprintf("The discussion paused. Continue lets it go on, and %s left of %d: /rooms continue %s.",
		strs.Agreeing(left, "time", "is", "are"), room.MaxContinues, found.ID)
}

// What /rooms log answers: the events read, oldest first, each on a line of its own with its seq and time
func chronicle(found room.Room, page room.Page) string {
	if len(page.Events) == 0 {
		return "The log of " + found.Name + " holds no events."
	}
	last := page.Events[len(page.Events)-1].Seq
	lines := []string{fmt.Sprintf("%s, events %d to %d of %d:", found.Name, page.Events[0].Seq, last, page.Latest)}
	for _, event := range page.Events {
		if said, shown := happened(found, event); shown {
			lines = append(lines, fmt.Sprintf("#%d %s  %s", event.Seq, when(event.At), said))
		}
	}
	if page.More {
		lines = append(lines, fmt.Sprintf("The events after #%d did not fit in one read. A smaller count tells the newest, such as "+
			"/rooms log %s 5.", last, found.ID))
	}
	return strings.Join(lines, "\n")
}

// The text of a message as a line of a log tells it, its later lines indented under the first, then the files it carries and the members
// they are for
func spoken(found room.Room, text string, files []room.File, to []string) string {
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
			members[i] = memberOf(found, id)
		}
		carried += ", for " + strs.And(members)
	}
	if said == "" {
		return "[" + carried + "]"
	}
	return said + " [" + carried + "]"
}

// One event of the log of the room as a line tells it, in the words of the Rooms screen; false for a discussion that came to rest with
// every member having had its say, which is shown as nothing
func happened(found room.Room, event room.Event) (string, bool) {
	switch said := event.Payload.(type) {
	case room.Message:
		return cmp.Or(event.Actor.Name, event.Actor.Profile, "you") + ": " + spoken(found, said.Text, said.Files, nil), true
	case room.Reply:
		return memberOf(found, said.Member) + ": " + spoken(found, said.Text, said.Files, said.To), true
	case room.Start:
		if said.Generation > 1 {
			return fmt.Sprintf("%s began the reply again, the %s try.", memberOf(found, said.Member), strs.Place(int(said.Generation))), true
		}
		return memberOf(found, said.Member) + " began a reply.", true
	case room.Settlement:
		if said.Passed {
			return memberOf(found, said.Member) + " passed.", true
		}
		return memberOf(found, said.Member) + " answered.", true
	case room.Failure:
		return fmt.Sprintf("%s could not answer: %s.", memberOf(found, said.Member), clause(said.Error)), true
	case room.Cancellation:
		return memberOf(found, said.Member) + " was stopped.", true
	case room.Deferral:
		return fmt.Sprintf("%s will answer later (%s).", memberOf(found, said.Member), clause(said.Reason)), true
	case room.Creation:
		seats := make([]string, len(said.Members))
		for i, id := range said.Members {
			seats[i] = memberOf(found, id)
		}
		return fmt.Sprintf("The room was made as %s, seating %s.", said.Name, strs.And(seats)), true
	case room.Renaming:
		return "Renamed to " + said.Name + ".", true
	case room.Disbanding:
		return "The room was disbanded.", true
	case room.Halt:
		return "The work in the room was stopped.", true
	case room.Activity:
		if said.Status != room.ActivityBounded {
			return "", false
		}
		return "The discussion paused. Continue lets it go on.", true
	case room.Continuation:
		return fmt.Sprintf("The discussion was let go on, the %s time of %d.", strs.Place(said.Grant), room.MaxContinues), true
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
		return fmt.Sprintf("%s hosts the room from here on, at epoch %d, taken over from %s.", said.Authority, said.Epoch, said.Previous), true
	case room.Loss:
		return fmt.Sprintf("%s took the room over from %s, which hosts it no more.", said.Authority, said.Previous), true
	}
	return event.Kind(), true
}
