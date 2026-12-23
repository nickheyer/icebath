package policy

import (
	"cmp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Outcome reason constants written to host events.
const (
	// stopped indicates a reply was cancelled by a room stop or user discard.
	stopped = "stopped"
	// superseded indicates a reply was cancelled because a newer message arrived on the thread.
	superseded = "superseded_by_newer_message"
	// unavailable defers a reply when the task result is missing an explicit reason.
	unavailable = "member_unavailable"
	// prepareFailed indicates repeated room preparation failures.
	prepareFailed = "prepare_failed"
)

// Publish returns the reserve drafts (reply and outcome, plus any lead assignment) for a terminal or deferred task.
// Events must match rosters element-for-element. Direct passes convert to failures, and lead routing tasks settle as passes without posting.
func Publish(found room.Room, task room.Task, events []room.Event, rosters [][]room.Member) ([]room.Draft, error) {
	if err := seats(found.Members, "The room"); err != nil {
		return nil, err
	}
	member, seated := found.Member(task.Work.Member)
	switch {
	case task.Room != found.ID:
		return nil, broken("Task %s belongs to room %s, not %s.", task.Task, task.Room, found.ID)
	case !seated:
		return nil, broken("Task %s belongs to %s, who is not a member of the room.", task.Task, task.Work.Member)
	case task.Status != room.Settled && task.Status != room.Failed && task.Status != room.Cancelled && task.Status != room.Deferred:
		return nil, broken("Reply from @%s has status %s and cannot be published yet.", member.Handle, task.Status)
	}
	at := task.Coordinates()
	parsed, err := placed(found.Members, at)
	if err != nil {
		return nil, err
	}
	if parsed.source != task.Work.Source || parsed.seen != task.Work.Seen {
		return nil, broken("Reply from @%s has a turn pointing to a different message or read position than its task.", member.Handle)
	}
	if _, err := follow(found, events, rosters); err != nil {
		return nil, err
	}
	reply := ReplyID(task)
	var asked room.Message
	var answers, visible, newer bool
	var logged []room.Event
	for _, event := range events {
		switch said := event.Payload.(type) {
		case room.Message:
			switch {
			case event.Seq == task.Work.Source:
				asked = said
				answers = event.ID == task.Work.Discussion && said.Thread == task.Thread
			case event.Seq > task.Work.Source && said.Thread == task.Thread:
				newer = true
			}
		case room.Reply:
			if said.Task != task.Task {
				continue
			}
			if event.ID != reply || said.Coordinates != at {
				return nil, broken("Log contains a reply from @%s that does not match its task.", member.Handle)
			}
			visible = true
		case room.Settlement, room.Failure, room.Cancellation:
			if of, _ := coordinatesOf(said); of.Task == task.Task {
				logged = append(logged, event)
			}
		}
	}
	if !answers {
		return nil, broken("Source message for @%s reply does not match the log.", member.Handle)
	}
	// Once a reply is already logged, finish publishing its outcome regardless of newer messages.
	if visible {
		newer = false
	}
	var result room.Result
	if task.Result != nil {
		result = *task.Result
	}
	status := task.Status
	if newer && status != room.Deferred {
		status = room.Cancelled
	}
	text := strings.ToValidUTF8(strings.TrimSpace(result.Text), string(utf8.RuneError))
	if status == room.Settled && len(result.Files) == 0 && Passed(text) && direct(found.Members, asked, member, task.Work.Round) {
		status, result = room.Failed, room.Result{Error: "@" + member.Handle + " was addressed directly and passed instead of answering."}
	}
	// Lead routing tasks record the lead assignment before settling and never post a reply.
	var handed []room.Draft
	if task.Work.Routing {
		handed = assigned(found, task, status, text)
		text, result.Files = "", nil
	}
	outcome := room.Draft{Binding: found.Binding(), ID: terminalID(task.Task), Reserve: true}
	var drafts []room.Draft
	switch status {
	case room.Settled:
		text = cut(text, MaxTextBytes, truncated)
		if Passed(text) && len(result.Files) == 0 {
			outcome.Payload = room.Settlement{Coordinates: at, Seen: task.Work.Seen, Passed: true}
		} else {
			if Passed(text) {
				text = ""
			}
			drafts = append(drafts, room.Draft{Binding: found.Binding(), ID: reply, Reserve: true, Actor: room.Actor{Kind: room.ActorMember,
				ID: member.ID, Name: cmp.Or(strs.Line(member.Name), member.Handle), Profile: member.Profile},
				Payload: room.Reply{Coordinates: at, Text: text, Files: result.Files, To: result.To}})
			outcome.Payload = room.Settlement{Coordinates: at, Seen: task.Work.Seen, Reply: reply}
		}
	case room.Failed:
		why := cut(strings.ToValidUTF8(strs.Filled(result.Error, result.Text), string(utf8.RuneError)), MaxTextBytes, "...")
		if why == "" {
			why = "The reply failed without an error message."
		}
		outcome.Payload = room.Failure{Coordinates: at, Seen: task.Work.Seen, Error: why, Reason: Reason(result.Reason, why)}
	case room.Cancelled:
		why := stopped
		if newer {
			why = superseded
		}
		outcome.Payload = room.Cancellation{Coordinates: at, Seen: task.Work.Seen, Reason: why}
	case room.Deferred:
		if task.Generation < 1 {
			return nil, broken("Reply from @%s was deferred before it started.", member.Handle)
		}
		outcome.ID = deferredID(task.Task, task.Generation)
		outcome.Payload = room.Deferral{Coordinates: at, Seen: task.Work.Seen, Generation: task.Generation,
			Reason: cmp.Or(strings.TrimSpace(result.Reason), unavailable)}
	}
	drafts = append(drafts, outcome)
	// Ensure logged events match the generated drafts so re-appending only replays existing entries.
	if visible && len(drafts) == 1 {
		return nil, broken("Log contains a reply from @%s, but its task ended without a reply.", member.Handle)
	}
	for _, event := range logged {
		if event.ID != outcome.ID || event.Kind() != outcome.Payload.Kind() {
			return nil, broken("Log and task disagree on the outcome for @%s reply.", member.Handle)
		}
	}
	return append(handed, drafts...), nil
}

// Record returns the turn.tools draft listing the tool calls behind the reply that drafts post for task, or false when task posts no
// reply or used no tools. It goes after the reply's outcome and outside the reserve, so a room near its limits leaves it out.
func Record(found room.Room, task room.Task, drafts []room.Draft) (room.Draft, bool) {
	if task.Result == nil || len(task.Result.Tools) == 0 || task.Work.Routing {
		return room.Draft{}, false
	}
	reply := ReplyID(task)
	if !slices.ContainsFunc(drafts, func(draft room.Draft) bool { return draft.ID == reply }) {
		return room.Draft{}, false
	}
	kept := task.Result.Tools[:min(len(task.Result.Tools), room.MaxToolRecords)]
	return room.Draft{Binding: found.Binding(), ID: toolsID(task.Task), Payload: room.Tools{Member: task.Work.Member, Reply: reply,
		Tools: slices.Clone(kept), Omitted: max(task.Result.Omitted, 0) + len(task.Result.Tools) - len(kept)}}, true
}

// Started returns the non-reserve turn.started draft for the current attempt, preserving the reserve for terminal outcomes.
func Started(found room.Room, task room.Task) room.Draft {
	return room.Draft{Binding: found.Binding(), ID: startedID(task.Task, task.Generation),
		Payload: room.Start{Coordinates: task.Coordinates(), Generation: task.Generation}}
}

// Continue returns a fenced room.continued draft for a paused discussion.
func Continue(found room.Room, pause room.Pause) (room.Draft, error) {
	switch {
	case !pause.Paused:
		return room.Draft{}, refused("This discussion is not paused, so there is nothing to continue.")
	case pause.Grants >= room.MaxContinues:
		return room.Draft{}, refused("This discussion was already continued %d times, which is the limit.", room.MaxContinues)
	case !messageShape().MatchString(pause.Discussion) || !shaped(pause.Thread):
		return room.Draft{}, refused("%s is not a valid room discussion ID. A discussion ID comes from its opening message.",
			pause.Discussion)
	}
	grant := pause.Grants + 1
	return room.Draft{Binding: found.Binding(), ID: continueID(pause.Discussion, grant), After: pause.Latest, Fenced: true,
		Payload: room.Continuation{Discussion: pause.Discussion, Thread: pause.Thread, Grant: grant}}, nil
}

// Outage returns a reserve member.unavailable draft under prepare-stalled:<latest> with a single-line error reason.
func Outage(found room.Room, latest int64, why string) room.Draft {
	why = strs.Line(why)
	if why == "" {
		why = "Members could not be dispatched their replies."
	}
	return room.Draft{Binding: found.Binding(), ID: stallID(max(latest, 0)), Payload: room.Outage{Error: why, Reason: prepareFailed},
		Reserve: true}
}
