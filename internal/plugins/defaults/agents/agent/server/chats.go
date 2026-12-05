package server

import (
	"context"
	"errors"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentlaunch "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/launch"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/tools"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Largest image of a chat's message handed to the model as it is, a bigger one being named by where it is kept alone
const chatImageLimit = 20 << 20

// How often a session followed for its chat is looked at for whether the agent still holds it
const heldEvery = 15 * time.Second

// The agent as the chat apps see it: what answers the people who write there. It holds the agent rather than embedding it, so the host of
// the chat apps closing its registrants never closes the agent, which the server it serves closes
type Chats struct {
	Agent *Agent
}

// The agent as what answers in the chats of the chat apps
func (a *Agent) Chats() Chats {
	return Chats{Agent: a}
}

// The agent brings no chat apps of its own
func (Chats) Platforms(*config.Config) []gateway.Platform { return nil }

// Sends what a user wrote in a chat into its session, as a window's message goes: a command runs, anything else is queued, steers the
// reply or stops it as the session's settings say. The images it carried go to the model with it, a command that lists the commands
// lists those the user may run in the chat alone, the ones the chat answers itself among them, and a command typed bare that sets
// something the user picks, such as /model, asks it as a question of the chat
func (c Chats) Send(ctx context.Context, session string, said gateway.Said) error {
	// A note is told with the next reply, and starts none itself
	if said.Note {
		c.Agent.noteNext(session, said.Text)
		return nil
	}
	var media []*sessionsv1.Media
	for _, file := range said.Files {
		if file.Kind != gateway.Image && file.Kind != gateway.Sticker {
			continue
		}
		info, err := os.Stat(file.Path)
		if err != nil || info.Size() > chatImageLimit {
			continue
		}
		data, err := os.ReadFile(file.Path)
		if err != nil {
			continue
		}
		kind, _, _ := mime.ParseMediaType(file.MIME)
		if !strings.HasPrefix(kind, "image/") {
			if kind = mime.TypeByExtension(strings.ToLower(filepath.Ext(file.Path))); !strings.HasPrefix(kind, "image/") {
				kind = http.DetectContentType(data)
			}
		}
		if strings.HasPrefix(kind, "image/") {
			media = append(media, &sessionsv1.Media{MimeType: kind, Data: data})
		}
	}
	known := make([]string, len(said.Known))
	answered := make([]slash.Command, len(said.Known))
	for i, command := range said.Known {
		known[i] = command.Name
		answered[i] = slash.Command{Name: command.Name, Aliases: command.Aliases, Usage: command.Usage, Help: command.Help,
			Steers: command.Steers}
	}
	// What the user said aloud is answered as speech is, and what they said over a reply read aloud tells the model it was cut off
	return c.Agent.wrote(ctx, session, writing{text: said.Text, voice: said.Spoken, interrupted: said.Cut, known: known, answered: answered,
		commands: said.Commands, picks: true, media: media, grace: said.Grace, platform: said.ID, waits: said.Waits, surface: said.Platform})
}

// What a session keeps of a message its writer took back in a chat app
const retracted = "[The user took this message back, so what it said is gone.]"

// Takes back a message a user sent the session from a chat app, by the id the app knows it by. One that still waits, in the queue or
// as a steer of the reply, is taken out before the agent reads it. One the agent read keeps its place, and what it said and carried is
// replaced by a line saying it was taken back, in the session and in every copy of it, which the windows of the session then show.
// Reworded names lines the session was shown of the message as part of other messages, each with what takes its place there
func (c Chats) Retract(ctx context.Context, session, id string, reworded map[string]string) error {
	if id == "" {
		return nil
	}
	a := c.Agent
	a.mu.Lock()
	r := a.runs[session]
	a.mu.Unlock()
	if r != nil {
		r.mu.Lock()
		waiting := len(r.queue) + len(r.steering)
		for _, s := range slices.Clone(r.steering) {
			if s.from == fromPerson && s.of == nil && s.platform == id {
				s.dropped = true
				r.steering = slices.DeleteFunc(r.steering, func(other *steer) bool { return other == s })
				a.settleAdmission(r, s.admission)
			}
		}
		r.queue = slices.DeleteFunc(r.queue, func(q queued) bool {
			if q.platform != id {
				return false
			}
			a.settleAdmission(r, q.admission)
			q.ticket.end(turnEnd{stopped: true})
			return true
		})
		if len(r.queue)+len(r.steering) != waiting {
			r.unhold()
			r.publishQueue()
		}
		r.mu.Unlock()
	}
	store, err := a.store()
	if err != nil {
		return err
	}
	if r != nil {
		r.writing.Lock()
		defer r.writing.Unlock()
	}
	changed, err := store.Retract(ctx, session, id, retracted, reworded)
	if err != nil || r == nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, message := range changed {
		r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Changed{Changed: message}})
	}
	return nil
}

// Follow sends what the session does after the call: what the agent writes, the notices and questions for the user, and when a reply starts
// and ends. The channel closes once the context ends, the agent releases the session, or the listener falls too far behind, after which
// the chat reads what it missed from the transcript. A session that the agent does not run is taken up when hold is set, and otherwise
// Follow returns a nil channel.
func (c Chats) Follow(ctx context.Context, session string, hold bool) (<-chan gateway.Event, error) {
	a := c.Agent
	a.mu.Lock()
	r := a.runs[session]
	a.mu.Unlock()
	if r == nil {
		if !hold {
			return nil, nil
		}
		var err error
		if r, err = a.run(session); err != nil {
			return nil, err
		}
	}
	events := make(chan *agentv1.WatchResponse, 1024)
	standing, _ := chatEvent(a.state(r))
	r.mu.Lock()
	r.watchers[events] = nil
	busy := r.busy
	questions := r.questions
	r.mu.Unlock()
	prompts := a.approvals.Pending(r.sessionID())
	out := make(chan gateway.Event)
	started := a.aside(func() {
		defer close(out)
		defer func() {
			r.mu.Lock()
			delete(r.watchers, events)
			r.mu.Unlock()
		}()
		tell := func(event gateway.Event) bool {
			select {
			case out <- event:
				return true
			case <-ctx.Done():
				return false
			case <-a.ctx.Done():
				return false
			}
		}
		// What stands as the following starts: how the session stands, a reply running, and what waits on the user
		if standing.Standing != nil && !tell(standing) {
			return
		}
		if busy && !tell(gateway.Event{Busy: true}) {
			return
		}
		if len(prompts) > 0 && !tell(gateway.Event{Prompted: true, Approvals: chatApprovals(approvalsEvent(prompts).GetApprovals())}) {
			return
		}
		if questions != nil && !tell(gateway.Event{Asked: true, Questions: chatQuestions(questions)}) {
			return
		}
		held := time.NewTicker(heldEvery)
		defer held.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-a.ctx.Done():
				return
			case <-held.C:
				// A session the agent closed says nothing more, and one held again later is another run of it
				if !a.holds(r) {
					return
				}
			case event, ok := <-events:
				if !ok {
					return
				}
				told, is := chatEvent(event)
				// What the reply holds of how far it got and which model served it goes with its messages, its tool calls and what became
				// of a message sent meanwhile
				if is && (told.Message != 0 || len(told.Calls) > 0 || told.Taken != "") {
					r.mu.Lock()
					told.Step, told.Steps, told.Model, told.Served = r.step, r.steps, r.asked, r.served
					r.mu.Unlock()
				}
				// The end of the reply carries the line that closes it, which a chat app shows where its settings ask (spent.go)
				if is && told.Idle {
					told.Summary = a.closingLine(ctx, r.sessionID())
				}
				if is && !tell(told) {
					return
				}
			}
		}
	})
	// An agent that is closing follows nothing more
	if !started {
		r.mu.Lock()
		delete(r.watchers, events)
		r.mu.Unlock()
		return nil, nil
	}
	return out, nil
}

// Mark a warning of the agent starts with, as its notices write one
const warningMark = "⚠"

// What a chat tells a person the first time a message they sent while the agent worked was queued, read at its next step or stopped
// the reply: how /busy changes what becomes of such a message
var busyTips = map[string]string{
	gateway.TakenQueued: "💡 Tip: your message was queued rather than stopping the reply. Send /busy " + agentconfig.BusyInterrupt +
		" to make new messages stop the reply immediately, or /busy status to see the current mode. This tip shows once.",
	gateway.TakenSteered: "💡 Tip: your message was added to the current reply and is read at its next step, rather than stopping it. Send /busy " +
		agentconfig.BusyInterrupt + " or /busy " + agentconfig.BusyQueue + " to change that, or /busy status to see the current mode. " +
		"This tip shows once.",
	gateway.TakenStopping: "💡 Tip: the reply was stopped to answer you. Send /busy " + agentconfig.BusyQueue +
		" to make new messages wait for the reply, /busy " + agentconfig.BusySteer + " to have them read at its next step, or /busy " +
		"status to see the current mode. This tip shows once.",
}

// What a chat hears of an event of its session, false for one a chat does not show
func chatEvent(event *agentv1.WatchResponse) (gateway.Event, bool) {
	switch e := event.GetEvent().(type) {
	case *agentv1.WatchResponse_Message:
		calls := chatCalls(e.Message)
		var reasoning string
		if e.Message.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && !e.Message.GetRemoved() {
			reasoning = strings.TrimSpace(e.Message.GetReasoning())
		}
		if e.Message.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || strings.TrimSpace(e.Message.GetText()) == "" || e.Message.GetId() == 0 {
			return gateway.Event{Calls: calls, Reasoning: reasoning}, len(calls) > 0
		}
		return gateway.Event{Message: e.Message.GetId(), Text: e.Message.GetText(), Interim: len(e.Message.GetToolCalls()) > 0,
			Calls: calls, Reasoning: reasoning}, true
	case *agentv1.WatchResponse_Delta:
		if e.Delta.GetText() == "" && !e.Delta.GetRestart() {
			return gateway.Event{}, false
		}
		return gateway.Event{Delta: e.Delta.GetText(), Restart: e.Delta.GetRestart()}, true
	case *agentv1.WatchResponse_State:
		return gateway.Event{Standing: &gateway.Standing{Model: e.State.GetModel(), Used: e.State.GetContextUsed(),
			Window: e.State.GetContextMax()}}, true
	case *agentv1.WatchResponse_Notice:
		// What became of a message sent while the agent worked is told as that, which the chat words as its settings say
		switch {
		case strings.TrimSpace(e.Notice) == "":
			return gateway.Event{}, false
		case e.Notice == queuedNote:
			return gateway.Event{Taken: gateway.TakenQueued, Tip: busyTips[gateway.TakenQueued]}, true
		case e.Notice == stoppingNote:
			return gateway.Event{Taken: gateway.TakenStopping, Tip: busyTips[gateway.TakenStopping]}, true
		case strings.HasPrefix(e.Notice, steeredLead):
			return gateway.Event{Taken: gateway.TakenSteered, Tip: busyTips[gateway.TakenSteered]}, true
		}
		failed := strings.HasPrefix(e.Notice, agentlaunch.Failed)
		// What a command did opens with the command as it was typed (echo), and is short, as is the word that the reply stopped
		short := strings.HasPrefix(e.Notice, "`") || e.Notice == agentlaunch.Stopped
		return gateway.Event{Notice: e.Notice, Cut: e.Notice == agentlaunch.Stopped, Failed: failed,
			Warning: failed || strings.HasPrefix(e.Notice, warningMark), Short: short && !failed}, true
	case *agentv1.WatchResponse_Busy:
		return gateway.Event{Busy: e.Busy, Idle: !e.Busy}, true
	case *agentv1.WatchResponse_Activity:
		return gateway.Event{Activity: e.Activity}, e.Activity != ""
	case *agentv1.WatchResponse_Continued:
		return gateway.Event{Continued: e.Continued}, e.Continued != ""
	case *agentv1.WatchResponse_Approvals:
		return gateway.Event{Prompted: true, Approvals: chatApprovals(e.Approvals)}, true
	case *agentv1.WatchResponse_Questions:
		return gateway.Event{Asked: true, Questions: chatQuestions(e.Questions)}, true
	}
	return gateway.Event{}, false
}

// The tool calls a message of the transcript starts or ends, as a chat hears of them: those a message of the agent makes, or the one a
// tool's result ends
func chatCalls(message *sessionsv1.Message) []gateway.Call {
	if message.GetRemoved() {
		return nil
	}
	switch message.GetRole() {
	case sessionsv1.Role_ROLE_ASSISTANT:
		var calls []gateway.Call
		for _, call := range message.GetToolCalls() {
			// A call through tool search is heard of as a call of the tool it runs
			call = tools.Shown(call)
			calls = append(calls, gateway.Call{ID: call.GetId(), Tool: call.GetName(), Arguments: call.GetArguments()})
		}
		return calls
	case sessionsv1.Role_ROLE_TOOL:
		return []gateway.Call{{ID: message.GetToolCallId(), Tool: message.GetToolName(), Ended: true, Failed: message.GetFailed()}}
	}
	return nil
}

// The approval prompts waiting as a chat shows them
func chatApprovals(waiting *agentv1.Approvals) []gateway.Approval {
	var out []gateway.Approval
	for _, p := range waiting.GetPending() {
		approval := gateway.Approval{ID: p.GetId(), Command: p.GetCommand(), Reason: p.GetReason(), Title: p.GetTitle(),
			Deadline: p.GetDeadline().AsTime()}
		for _, choice := range p.GetChoices() {
			approval.Choices = append(approval.Choices, gateway.Choice{Value: choice.GetValue(), Label: choice.GetLabel()})
		}
		out = append(out, approval)
	}
	return out
}

// The questions the agent waits on that have no answer yet, as a chat asks them. nil once none is left
func chatQuestions(set *agentv1.Questions) *gateway.Questions {
	if set.GetId() == "" {
		return nil
	}
	out := &gateway.Questions{ID: set.GetId(), From: set.GetFrom()}
	for _, q := range set.GetQuestions() {
		if _, answered := set.GetAnswers()[q.GetId()]; answered {
			continue
		}
		out.Questions = append(out.Questions, gateway.Question{ID: q.GetId(), Text: q.GetText(), Choices: q.GetChoices(),
			Multi: q.GetMultiSelect(), Secret: q.GetSecret(), Closed: q.GetClosed()})
	}
	if len(out.Questions) == 0 {
		return nil
	}
	return out
}

// Stops the reply running in the session. One the agent does not hold has none
func (c Chats) Stop(_ context.Context, session string) error {
	a := c.Agent
	a.mu.Lock()
	r := a.runs[session]
	a.mu.Unlock()
	if r == nil {
		return nil
	}
	return a.Stop(session)
}

// Answers the approval prompt of the id with one of the choices it takes
func (c Chats) Approve(_ context.Context, session, id, choice string) error {
	var err error
	if choice == approvals.Deny {
		_, err = c.Agent.Deny(session, approvals.Answer{ID: id})
	} else {
		_, err = c.Agent.Approve(session, approvals.Answer{ID: id, Choice: choice})
	}
	return err
}

// Answers one question of the set the agent asked
func (c Chats) Answer(_ context.Context, session, set, question string, values []string) error {
	_, err := c.Agent.Answer(session, set, question, values)
	return err
}

// Ends the session a chat leaves for the next: its reply stops, it ends for the reason given as its hooks know it, what they have to say
// is told in the next, and on_session_reset hears of both
func (c Chats) Leave(ctx context.Context, left, next, reason string) error {
	return c.Agent.leaveFor(ctx, left, next, reason, hooks.StopNewSession)
}

// Takes the session up in this process for a chat app to go on in it, refused with *sessions.Elsewhere while another icebath runs it
func (c Chats) Hold(_ context.Context, session string) error {
	_, err := c.Agent.run(session)
	return err
}

// Lets go of the session this process runs once the command running in it has told its note, so another icebath may take it up; its
// windows go on viewing it. Nothing for a session not run here
func (c Chats) Release(_ context.Context, session string) error {
	if r := c.Agent.here(session); r != nil {
		r.released.Store(true)
	}
	return nil
}

// Lets go of the session this process runs now, so another icebath or a window may take it up. Nothing for a session not run here
func (c Chats) Drop(_ context.Context, session string) error {
	if r := c.Agent.here(session); r != nil {
		c.Agent.close(r, "")
	}
	return nil
}

// End ends a session now because its window starts a new session, and returns the messages that its hooks have for the user. The session
// that takes its place names it with its first message, and on_session_reset hears of both then.
func (a *Agent) End(ctx context.Context, id string) ([]string, error) {
	return a.end(ctx, id, "", sessions.EndNewSession, hooks.StopNewSession)
}

// end ends a session for the boundary reason given and returns the messages that its hooks have for the user. In this process, when it
// runs the session, the reply is stopped and the session is no longer run. Otherwise the store marks the session ended, unless another
// process runs it, which then ends it itself. next is the session that takes its place, empty when none exists yet. Ending a session
// that ended before changes nothing: its hooks hear of the end one time, and the store keeps the first end.
func (a *Agent) end(ctx context.Context, id, next, reason, stop string) ([]string, error) {
	messages := a.endSession(ctx, id, reason, next)
	if old := a.here(id); old != nil {
		old.mu.Lock()
		old.halts(stop)
		old.mu.Unlock()
		a.close(old, reason)
	} else if store, err := a.store(); err != nil {
		return messages, err
	} else if err := store.End(context.WithoutCancel(ctx), id, reason); err != nil && !errors.As(err, new(*sessions.Elsewhere)) &&
		!errors.Is(err, sessions.ErrNotFound) {
		return messages, err
	}
	return messages, nil
}

// Ends the session left for the next for the boundary reason given: in this process when it runs the session, its reply stopped and the
// session let go of, otherwise in the store when no other process runs it. One another process runs is that process's to end. Its hooks
// hear it end, what they have to say is told in the next, and on_session_reset hears of both
func (a *Agent) leaveFor(ctx context.Context, left, next, reason, stop string) error {
	r, err := a.run(next)
	if err != nil {
		return err
	}
	messages, err := a.end(ctx, left, next, reason, stop)
	if err != nil {
		return err
	}
	for _, message := range messages {
		a.tell(r, message)
	}
	session, settings, err := a.stored(ctx, next)
	if err != nil {
		return err
	}
	a.hooks.Fire(context.WithoutCancel(ctx), settings, hooks.Reset{Session: hooks.Optional(next), Reason: reason, Platform: platformOf(session),
		Old: hooks.Optional(left), New: hooks.Optional(next)})
	return nil
}
