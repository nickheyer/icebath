package policy

import (
	"cmp"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Words the events of the host tell why by
const (
	// A reply stopped by a stop of the work of the room, or let go by the person
	stopped = "stopped"
	// A reply to a discussion a newer message of the person replaced
	superseded = "superseded_by_newer_message"
	// A reply put off that its task kept no reason for
	unavailable = "member_unavailable"
	// The preparation of a room failed time after time
	prepareFailed = "prepare_failed"
)

// Most characters of the notice that the members could not be given their replies: one line of the log a person reads at a glance
const maxNotice = 400

// What the log is told of a task that ended or was put off, from store.TaskEvents(task): the reply when it posted one, then the outcome;
// a reply to a discussion a newer message replaced is told as cancelled, unless the log holds the reply already. Every draft Reserve,
// none fenced
func Publish(found room.Room, task room.Task, events []room.Event) ([]room.Draft, error) {
	if err := seats(found); err != nil {
		return nil, err
	}
	member, seated := found.Member(task.Work.Member)
	switch {
	case task.Room != found.ID:
		return nil, broken("The reply %s is of the room %s, not of %s.", task.Task, task.Room, found.ID)
	case !seated:
		return nil, broken("The reply %s is of %s, whom the room does not seat.", task.Task, task.Work.Member)
	case task.Status != room.Settled && task.Status != room.Failed && task.Status != room.Cancelled && task.Status != room.Deferred:
		return nil, broken("The reply of @%s is %s, so nothing is told of it yet.", member.Handle, task.Status)
	}
	at := task.Coordinates()
	parsed, err := placed(found, at)
	if err != nil {
		return nil, err
	}
	if parsed.source != task.Work.Source || parsed.seen != task.Work.Seen {
		return nil, broken("The reply of @%s has a turn that names another message or another read than its task.", member.Handle)
	}
	if err := follow(found, events); err != nil {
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
				asked, answers = said, event.ID == task.Work.Discussion && said.Thread == task.Thread
			case event.Seq > task.Work.Source && said.Thread == task.Thread:
				newer = true
			}
		case room.Reply:
			if said.Task != task.Task {
				continue
			}
			if event.ID != reply || said.Coordinates != at {
				return nil, broken("The log holds a reply of @%s that is not the one its task gives.", member.Handle)
			}
			visible = true
		case room.Settlement, room.Failure, room.Cancellation:
			if of, _ := coordinatesOf(said); of.Task == task.Task {
				logged = append(logged, event)
			}
		}
	}
	if !answers {
		return nil, broken("The message the reply of @%s answers is not in the log as its task has it.", member.Handle)
	}
	// A reply the log holds already is told to its end as it began, whatever message came since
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
	if status == room.Settled && len(result.Files) == 0 && Passed(text) && direct(found, asked, member, task.Work.Round) {
		status, result = room.Failed, room.Result{Error: "@" + member.Handle + " was addressed directly and passed instead of answering."}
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
		why := cut(strings.ToValidUTF8(strs.Filled(result.Error, result.Text), string(utf8.RuneError)), MaxTextBytes, "…")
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
	// What the log holds of the task already is what these drafts say, so writing them again only finds them there
	if visible && len(drafts) == 1 {
		return nil, broken("The log holds the reply of @%s, and its task ended without one.", member.Handle)
	}
	for _, event := range logged {
		if event.ID != outcome.ID || event.Kind() != outcome.Payload.Kind() {
			return nil, broken("The log tells how the reply of @%s ended otherwise than its task ended.", member.Handle)
		}
	}
	return drafts, nil
}

// turn.started of the try the task is at, its Generation, under dstarted:<digest>:g<generation>. Written outside the reserve, so a room
// that is full keeps the reserve for how its replies end
func Started(found room.Room, task room.Task) room.Draft {
	return room.Draft{Binding: found.Binding(), ID: startedID(task.Task, task.Generation),
		Payload: room.Start{Coordinates: task.Coordinates(), Generation: task.Generation}}
}

// room.continued of a paused discussion, fenced on pause.Latest; a refusal when it is not paused or used every Continue
func Continue(found room.Room, pause room.Pause) (room.Draft, error) {
	switch {
	case !pause.Paused:
		return room.Draft{}, refused("This discussion is not paused, so Continue has nothing to let go on.")
	case pause.Grants >= room.MaxContinues:
		return room.Draft{}, refused("This discussion went on %d times already, as many as Continue lets one go on.", room.MaxContinues)
	case !messageShape.MatchString(pause.Discussion) || !shaped(pause.Thread):
		return room.Draft{}, refused("%s is no discussion of the room. A discussion is named by the id of the message that started it.",
			pause.Discussion)
	}
	grant := pause.Grants + 1
	return room.Draft{Binding: found.Binding(), ID: continueID(pause.Discussion, grant), After: pause.Latest, Fenced: true,
		Payload: room.Continuation{Discussion: pause.Discussion, Thread: pause.Thread, Grant: grant}}, nil
}

// member.unavailable that tells the room its members could not be given their replies, id prepare-stalled:<latest>, the why on one line
// and within what a notice holds. Written from the reserve, so it lands in a room that is full
func Outage(found room.Room, latest int64, why string) room.Draft {
	why = strs.Fit(strs.Line(why), maxNotice, "…")
	if why == "" {
		why = "The members could not be given their replies."
	}
	return room.Draft{Binding: found.Binding(), ID: stallID(max(latest, 0)), Payload: room.Outage{Error: why, Reason: prepareFailed},
		Reserve: true}
}
