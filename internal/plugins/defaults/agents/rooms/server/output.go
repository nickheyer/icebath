package server

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// when formats a timestamp to minute precision in the local time zone.
func when(at time.Time) string {
	return at.Local().Format("2006-01-02 15:04")
}

// clause normalizes text to a single line without a trailing period for inline sentences.
func clause(text string) string {
	return strings.TrimSuffix(strs.Line(text), ".")
}

// told returns the English sentences for a reason, led by a space to follow an earlier sentence, or "" without a reason.
func told(reason string) string {
	if words := reasoned(lang.English(), reason); words != "" {
		return " " + words
	}
	return ""
}

// named returns the display label for a member: name, handle, or ID.
func named(member room.Member) string {
	return cmp.Or(member.Name, member.Handle, member.ID)
}

// memberOf returns the display label for a current room member, or the raw ID if not found.
func memberOf(found room.Room, id string) string {
	if member, ok := found.Member(id); ok {
		return named(member)
	}
	return id
}

// handleOf returns the handle for a current room member, or the raw ID if not found.
func handleOf(found room.Room, id string) string {
	if member, ok := found.Member(id); ok {
		return member.Handle
	}
	return id
}

// asked returns a short inline description of an approval prompt.
func asked(ask room.Ask) string {
	return cmp.Or(clause(ask.Command), clause(ask.Title))
}

// stops formats the count of stopped replies as a sentence with an optional suffix.
func stops(n int, with string) string {
	if n == 0 {
		return "No reply was running or waiting."
	}
	return strs.Agreeing(n, "reply", "was", "were") + " stopped" + with + "."
}

// glance returns a comma-separated summary of active room conditions, or "" when idle.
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

// roster formats one page of the /rooms list response. Pages count from 1.
func roster(states []State, more, all bool, page int) string {
	if len(states) == 0 {
		switch {
		case page > 1:
			return fmt.Sprintf("No rooms on page %d. Run /rooms list to see the first page.", page)
		case all:
			return "No active or disbanded rooms found."
		}
		return "No rooms yet."
	}
	lines := []string{"Rooms (most recently updated first):"}
	if page > 1 {
		lines = []string{fmt.Sprintf("Rooms, page %d (most recently updated first):", page)}
	}
	for _, state := range states {
		members := make([]string, len(state.Room.Members))
		for i, member := range state.Room.Members {
			members[i] = named(member)
		}
		line := fmt.Sprintf("• %s  %s  %s", state.Room.Name, state.Room.ID, strs.And(members))
		if standing := glance(state); standing != "" {
			line += ": " + standing
		}
		lines = append(lines, line)
	}
	if more {
		next := "/rooms list " + strconv.Itoa(page+1)
		if all {
			next = "/rooms list --all " + strconv.Itoa(page+1)
		}
		lines = append(lines, "More rooms follow. Run "+next+" to see the next page.")
	}
	return strings.Join(append(lines, "/rooms show <room> shows a room's status."), "\n")
}

// welcomed formats the /rooms new response.
func welcomed(made room.Room, fresh bool) string {
	header := "Created " + made.Name + "."
	if !fresh {
		header = made.Name + " already exists."
	}
	seats := make([]string, len(made.Members))
	for i, member := range made.Members {
		seats[i] = fmt.Sprintf("%s @%s", named(member), member.Handle)
	}
	return fmt.Sprintf("%s Room ID: %s. Members: %s. Use /rooms send %s <text> to post a message.", header, made.ID, strs.And(seats),
		made.ID)
}

// described formats the /rooms show response with members, timestamps, replica/share status, active tasks, approvals, stalls, and pauses.
func described(state State) string {
	found := state.Room
	lines := []string{found.Name + "  " + found.ID, "Members:"}
	for _, member := range found.Members {
		if member.Peer == nil {
			lines = append(lines, fmt.Sprintf("  %s  @%s  profile %s", named(member), member.Handle, member.Profile))
			continue
		}
		line := fmt.Sprintf("  %s  @%s  %s on %s", named(member), member.Handle, cmp.Or(member.Peer.Profile, "the server profile"),
			cmp.Or(member.Peer.Name, member.Peer.Installation))
		if kept, ok := state.Links[member.ID]; ok {
			switch kept.Status {
			case room.LinkUnavailable:
				line += fmt.Sprintf(", unreachable: %s", clause(kept.Error))
			case room.LinkReauthorize:
				line += fmt.Sprintf(", needs re-authorization: %s", clause(kept.Error))
			}
		}
		lines = append(lines, line)
	}
	lines = append(lines, fmt.Sprintf("Created %s, last updated %s, %s in log.", when(found.Created), when(found.Updated),
		strs.Count(int(found.Latest), "event")))
	if copied := state.Replica; copied != nil {
		synced := "Not synced yet."
		if !copied.Synced.IsZero() {
			synced = "Last synced " + when(copied.Synced) + "."
		}
		lines = append(lines, fmt.Sprintf("Replica from %s, shared via profile %s. %s", copied.Label, copied.Profile, synced))
		if state.Queued > 0 {
			lines = append(lines, fmt.Sprintf("%s queued for %s, applied at the next sync.", strs.Count(state.Queued, "change"),
				copied.Label))
		}
	}
	for _, share := range state.Shares {
		line := fmt.Sprintf("Shared with %s via profile %s (%s synced).", share.Peer, share.Profile, strs.Count(int(share.Pushed),
			"event"))
		switch {
		case share.Removing:
			line = fmt.Sprintf("Unsharing from %s via profile %s. The next sync removes the copy there.", share.Peer, share.Profile)
		case share.Error != "":
			line += " Last sync failed: " + clause(share.Error) + "."
		}
		lines = append(lines, line)
	}
	if !found.Live() {
		return strings.Join(append(lines, "Disbanded "+when(found.Disbanded)+"."), "\n")
	}
	if !state.Here && state.Replica == nil {
		lines = append(lines, "Another icebath hosts this room, and replies run there.")
	}
	before := len(lines)
	for _, task := range state.Tasks {
		lines = append(lines, "• "+progress(found, task))
	}
	for _, ask := range state.Asks {
		lines = append(lines, "• "+awaited(found, ask))
	}
	if state.Stall.Stalled {
		lines = append(lines, fmt.Sprintf("• Room preparation failed: %s. Run /rooms retry %s to try again.",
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

// progress formats the status line for an active or pending reply task.
func progress(found room.Room, task room.Task) string {
	who, handle := memberOf(found, task.Work.Member), handleOf(found, task.Work.Member)
	switch task.Status {
	case room.Queued:
		return who + " is queued to reply."
	case room.Running:
		return who + " is replying."
	case room.Stopping:
		return who + " is stopping."
	case room.Indeterminate:
		return fmt.Sprintf("It is unknown whether %s replied. Run /rooms discard %s %s to discard the reply.", who, found.ID, handle)
	case room.Deferred:
		why := ""
		if task.Result != nil {
			why = told(task.Result.Reason)
		}
		return fmt.Sprintf("%s reply was deferred.%s Run /rooms retry %s %s to retry, or /rooms discard %s %s to discard.", who, why,
			found.ID, handle, found.ID, handle)
	}
	return fmt.Sprintf("Reply from %s: %s.", who, task.Status)
}

// awaited formats the status line for a pending or answered approval request.
func awaited(found room.Room, ask room.Ask) string {
	who, handle := memberOf(found, ask.Member), handleOf(found, ask.Member)
	if ask.Choice != "" {
		return fmt.Sprintf("%s received answer %s and will resume shortly.", who, ask.Choice)
	}
	prompt := who + " is waiting for your approval."
	switch {
	case ask.Command != "":
		prompt = fmt.Sprintf("%s requests permission to run %s.", who, clause(ask.Command))
	case ask.Title != "":
		prompt = fmt.Sprintf("%s asks: %s.", who, clause(ask.Title))
	}
	if !ask.Deadline.IsZero() {
		prompt += " Expires at " + when(ask.Deadline) + "."
	}
	return fmt.Sprintf("%s Run /rooms approve %s %s or /rooms deny %s %s to respond.", prompt, found.ID, handle, found.ID, handle)
}

// paused formats the status line for a paused discussion.
func paused(found room.Room, pause room.Pause) string {
	left := room.MaxContinues - pause.Grants
	if left <= 0 {
		return "The discussion paused and has reached its continue limit."
	}
	return fmt.Sprintf("The discussion paused. Run /rooms continue %s to resume (%d of %d continuations remaining).",
		found.ID, left, room.MaxContinues)
}

// chronicle formats the /rooms log response in chronological order, resolving historical member names from roster edits in the page.
func chronicle(found room.Room, page room.Page) string {
	if len(page.Events) == 0 {
		return "The log for " + found.Name + " is empty."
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
		lines = append(lines, fmt.Sprintf("Events after #%d did not fit in one response. Request fewer events to see the latest, such as "+
			"/rooms log %s 5.", last, found.ID))
	}
	return strings.Join(lines, "\n")
}

// seen reconstructs the active roster at each event in the page by walking backward from the current roster.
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

// known indexes every member in the current roster or any membership change in the page by member ID.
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

// cast resolves member names from the event's historical roster first, falling back to all known members in the page.
type cast struct {
	roster []room.Member
	known  map[string]room.Member
}

// seat looks up a member by ID in the event's roster, then in the page's known members.
func (s cast) seat(id string) (room.Member, bool) {
	for _, member := range s.roster {
		if member.ID == id {
			return member, true
		}
	}
	member, ok := s.known[id]
	return member, ok
}

// name returns the display label for a member ID, falling back to the raw ID.
func (s cast) name(id string) string {
	if member, ok := s.seat(id); ok {
		return named(member)
	}
	return id
}

// handle returns the handle /rooms commands take for a member ID, falling back to the raw ID.
func (s cast) handle(id string) string {
	if member, ok := s.seat(id); ok && member.Handle != "" {
		return member.Handle
	}
	return id
}

// spoken formats message or reply text with indented continuation lines and attached files.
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

// happened formats one log event for display, returning false when an event produces no visible output (such as a settled discussion).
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
			return fmt.Sprintf("%s retried the reply (%s attempt).", seated.name(said.Member), strs.Place(int(said.Generation))), true
		}
		return seated.name(said.Member) + " started a reply.", true
	case room.Settlement:
		if said.Passed {
			return seated.name(said.Member) + " passed.", true
		}
		return seated.name(said.Member) + " answered.", true
	case room.Failure:
		return fmt.Sprintf("%s failed to reply: %s.", seated.name(said.Member), clause(said.Error)), true
	case room.Cancellation:
		return "The reply from " + seated.name(said.Member) + " stopped." + told(said.Reason), true
	case room.Deferral:
		return "The reply from " + seated.name(said.Member) + " was deferred." + told(said.Reason) + " Run /rooms retry " + event.Room + " " +
			seated.handle(said.Member) + " to retry it.", true
	case room.Creation:
		names := make([]string, len(said.Members))
		for i, id := range said.Members {
			names[i] = seated.name(id)
		}
		return fmt.Sprintf("Created room %s with members %s.", said.Name, strs.And(names)), true
	case room.Renaming:
		return "Renamed to " + said.Name + ".", true
	case room.Disbanding:
		return "The room was disbanded.", true
	case room.Settings:
		return configured(seated, said), true
	case room.Membership:
		return reseated(said), true
	case room.Halt:
		return "Stopped room work.", true
	case room.Activity:
		if said.Status != room.ActivityBounded {
			return "", false
		}
		return "The discussion paused." + told(said.Reason) + " Run /rooms continue " + event.Room + " to resume it.", true
	case room.Continuation:
		return fmt.Sprintf("Continued discussion (%s of %d).", strs.Place(said.Grant), room.MaxContinues), true
	case room.Outage:
		return "Failed to prepare member replies: " + clause(said.Error) + ".", true
	case room.Claim:
		if said.Promoted {
			text := fmt.Sprintf("Resumed room at %s from its local replica because %s stopped hosting it", said.Authority, said.Previous)
			if why := clause(said.Reason); why != "" {
				text += ": " + why
			}
			return text + ".", true
		}
		return fmt.Sprintf("%s took over hosting the room at epoch %d (previously %s).", said.Authority, said.Epoch, said.Previous), true
	case room.Loss:
		return fmt.Sprintf("%s took over the room from %s.", said.Authority, said.Previous), true
	case room.Routed:
		switch {
		case said.Fallback:
			return "Automatic routing failed, so all members will reply.", true
		case said.Everyone:
			return "Routed the message to all members.", true
		}
		names := make([]string, len(said.Members))
		for i, id := range said.Members {
			names[i] = seated.name(id)
		}
		return "Routed the message to " + strs.And(names) + ".", true
	case room.Assignment:
		if said.Fallback {
			return "Lead " + seated.name(said.Lead) + " is handling the message directly.", true
		}
		names := make([]string, len(said.Members))
		for i, id := range said.Members {
			names[i] = seated.name(id)
		}
		return "Lead " + seated.name(said.Lead) + " assigned the message to " + strs.And(names) + ".", true
	case room.Tools:
		return seated.name(said.Member) + " used " + toolsUsed(said) + ".", true
	}
	// Every payload kind in the room package has a case above.
	return "", false
}

// toolsUsed lists the tool calls of a tool record with their outcome and duration, noting calls left out.
func toolsUsed(said room.Tools) string {
	calls := make([]string, 0, len(said.Tools)+1)
	for _, use := range said.Tools {
		call := use.Name
		var notes []string
		if use.Failed {
			notes = append(notes, "failed")
		}
		if use.Seconds != nil {
			notes = append(notes, strconv.FormatFloat(*use.Seconds, 'f', -1, 64)+"s")
		}
		if len(notes) > 0 {
			call += " (" + strings.Join(notes, ", ") + ")"
		}
		calls = append(calls, call)
	}
	if said.Omitted > 0 {
		calls = append(calls, strs.Count(said.Omitted, "more tool call"))
	}
	return strs.And(calls)
}

// configured formats a room settings event line.
func configured(seated cast, said room.Settings) string {
	routing := "all members reply to each message"
	switch said.Routing {
	case room.RoutingLead:
		routing = fmt.Sprintf("lead %s assigns each message to selected members", seated.name(said.Lead))
	case room.RoutingAuto:
		routing = "the room selects members for each message"
	}
	purpose := "no purpose is set"
	if text := clause(said.Purpose); text != "" {
		purpose = "purpose is \"" + text + "\""
	}
	line := "Updated room settings: " + strs.And([]string{routing, purpose}) + "."
	if notes := strings.TrimSpace(said.Notes); notes != "" {
		return line + " Notes:\n    " + strings.ReplaceAll(notes, "\n", "\n    ")
	}
	return line + " No notes are set."
}

// reseated formats a membership change event line.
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
		return "Reordered members: " + strs.And(seats) + "."
	}
	return "Updated members: " + strs.And(changes) + "."
}
