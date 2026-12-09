package policy

import (
	"cmp"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The reasons that the host events give for an outcome
const (
	// stopped ends a reply that a room stop reached or that the user discarded
	stopped = "stopped"
	// superseded ends a reply to a discussion that a newer user message replaced
	superseded = "superseded_by_newer_message"
	// unavailable defers a reply when the task result has an empty reason
	unavailable = "member_unavailable"
	// prepareFailed reports a room preparation that failed again and again
	prepareFailed = "prepare_failed"
)

// Publish returns the drafts that record a task that ended or was deferred, from the events that store.TaskEvents reads for it: the
// reply when the task posted one, and then the outcome. A reply to a discussion that a newer user message replaced is recorded as
// cancelled, unless the log already has the reply. Every draft writes from the reserve, and none is fenced. The rosters give the roster
// that the room seated when each event was written, one per event in event order, the way Store.Rosters reads them, and follow refuses
// a roster list of any other length. The task member must be seated now, because its outcome is written now. A settled pass from a
// member that the user addressed directly is recorded as failed, and the message is read against the roster that the room seats now.
// The routing task of a lead records the room.assignment of its pick ahead of its outcome and settles as a pass, its answer never posted
func Publish(found room.Room, task room.Task, events []room.Event, rosters [][]room.Member) ([]room.Draft, error) {
	if err := seats(found.Members, "The room"); err != nil {
		return nil, err
	}
	member, seated := found.Member(task.Work.Member)
	switch {
	case task.Room != found.ID:
		return nil, broken("The reply %s belongs to the room %s, not to %s.", task.Task, task.Room, found.ID)
	case !seated:
		return nil, broken("The reply %s belongs to %s, which is not a member in the room.", task.Task, task.Work.Member)
	case task.Status != room.Settled && task.Status != room.Failed && task.Status != room.Cancelled && task.Status != room.Deferred:
		return nil, broken("The reply from @%s is %s, so it can't be published yet.", member.Handle, task.Status)
	}
	at := task.Coordinates()
	parsed, err := placed(found.Members, at)
	if err != nil {
		return nil, err
	}
	if parsed.source != task.Work.Source || parsed.seen != task.Work.Seen {
		return nil, broken("The reply of @%s has a turn that names another message or another read than its task.", member.Handle)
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
				return nil, broken("The log has a reply from @%s that does not match its task.", member.Handle)
			}
			visible = true
		case room.Settlement, room.Failure, room.Cancellation:
			if of, _ := coordinatesOf(said); of.Task == task.Task {
				logged = append(logged, event)
			}
		}
	}
	if !answers {
		return nil, broken("The message answered by the reply from @%s does not match the log.", member.Handle)
	}
	// A reply already in the log is recorded to its end the way it began, regardless of any newer message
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
	// The routing task of a lead records whom the lead gave the message to ahead of how it ended, and its answer is never posted as a reply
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
			why = "The reply failed without saying why."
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
			return nil, broken("The reply of @%s was put off before it was ever started.", member.Handle)
		}
		outcome.ID = deferredID(task.Task, task.Generation)
		outcome.Payload = room.Deferral{Coordinates: at, Seen: task.Work.Seen, Generation: task.Generation,
			Reason: cmp.Or(strings.TrimSpace(result.Reason), unavailable)}
	}
	drafts = append(drafts, outcome)
	// The log events already written for the task match these drafts, so writing the drafts again only replays those events. A routing
	// task never posts a reply, so a reply of its task in the log is refused the same way
	if visible && len(drafts) == 1 {
		return nil, broken("The log holds the reply of @%s, and its task ended without one.", member.Handle)
	}
	for _, event := range logged {
		if event.ID != outcome.ID || event.Kind() != outcome.Payload.Kind() {
			return nil, broken("The log and the task disagree on the outcome for the reply from @%s.", member.Handle)
		}
	}
	return append(handed, drafts...), nil
}

// Started returns the turn.started draft for the task's current try, numbered by its Generation, under dstarted:<digest>:g<generation>.
// It writes outside the reserve, so a full room keeps the reserve for recording how its replies end
func Started(found room.Room, task room.Task) room.Draft {
	return room.Draft{Binding: found.Binding(), ID: startedID(task.Task, task.Generation),
		Payload: room.Start{Coordinates: task.Coordinates(), Generation: task.Generation}}
}

// Continue returns the room.continued draft for a paused discussion, fenced on pause.Latest. It refuses a discussion that is not
// paused or that used every continue
func Continue(found room.Room, pause room.Pause) (room.Draft, error) {
	switch {
	case !pause.Paused:
		return room.Draft{}, refused("This discussion is not paused, so there is nothing to continue.")
	case pause.Grants >= room.MaxContinues:
		return room.Draft{}, refused("This discussion was already continued %d times, which is the limit.", room.MaxContinues)
	case !messageShape.MatchString(pause.Discussion) || !shaped(pause.Thread):
		return room.Draft{}, refused("%s is not a discussion in the room. A discussion's id is the id from its first message.",
			pause.Discussion)
	}
	grant := pause.Grants + 1
	return room.Draft{Binding: found.Binding(), ID: continueID(pause.Discussion, grant), After: pause.Latest, Fenced: true,
		Payload: room.Continuation{Discussion: pause.Discussion, Thread: pause.Thread, Grant: grant}}, nil
}

// Outage returns the member.unavailable draft that records why the room members could not get their replies, under the id
// prepare-stalled:<latest>, with the full reason on one line. It writes from the reserve, so it lands in a full room too
func Outage(found room.Room, latest int64, why string) room.Draft {
	why = strs.Line(why)
	if why == "" {
		why = "The members could not be given their replies."
	}
	return room.Draft{Binding: found.Binding(), ID: stallID(max(latest, 0)), Payload: room.Outage{Error: why, Reason: prepareFailed},
		Reserve: true}
}
