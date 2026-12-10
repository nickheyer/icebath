package server

import (
	"cmp"
	"context"
	"errors"
	"mime"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/images"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentfailure "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	agentlaunch "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/launch"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/tools"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Largest chat message image sent to the model unchanged. A bigger image reaches the model only by its saved path
const chatImageLimit = 20 << 20

// How often a session followed for its chat is looked at for whether the agent still holds it
const heldEvery = 15 * time.Second

// The agent from the chat apps' side: it answers the people who write there. Chats keeps a pointer to the agent rather than embedding
// it, so when the chat app host closes its registrants, the agent stays open. The server the agent serves closes it
type Chats struct {
	Agent *Agent
}

// The agent that answers in every chat app conversation
func (a *Agent) Chats() Chats {
	return Chats{Agent: a}
}

// The agent itself has no chat apps
func (Chats) Platforms(*config.Config) []gateway.Platform { return nil }

// Sends what a user wrote in a chat into its session, the same way a window message goes: a command runs, and anything else is queued,
// steers the reply or stops it, following the session's settings. Its images go to the model with it. A command that lists the commands
// lists only those the user may run in the chat, including the commands the chat answers itself. A bare command that sets something the
// user picks, such as /model, asks for the value as a chat question
func (c Chats) Send(ctx context.Context, session string, said gateway.Said) error {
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
		fitted, converted, err := fitImage(data, kind, images.Universal)
		if err != nil {
			log.Warn().Str("session", session).Str("type", kind).Err(err).Msg("An image from a chat is no image a model can be handed, so it is left out")
			continue
		}
		media = append(media, &sessionsv1.Media{MimeType: fitted, Data: converted})
	}
	known := make([]string, len(said.Known))
	answered := make([]slash.Command, len(said.Known))
	for i, command := range said.Known {
		known[i] = command.Name
		answered[i] = slash.Command{Name: command.Name, Aliases: command.Aliases, Usage: command.Usage, Help: command.Help,
			Steers: command.Steers}
	}
	// The person or bot who wrote it in the chat is the author of the turn it starts, cleaned as any record of an author
	author, _ := tools.CleanAuthor(said.From.ID, said.From.Name, said.From.Bot, 0, "")
	// Speech from the user gets a spoken answer, and speech over a reply read aloud tells the model the reply was cut off. The words the
	// user typed alone title the session and alone attach with @, and the message as they wrote it, without what the chat put above it,
	// is what the session shows and the hooks and memory read
	return c.Agent.wrote(ctx, session, writing{text: said.Text, voice: said.Spoken, interrupted: said.Cut, known: known, answered: answered,
		commands: said.Commands, picks: true, media: media, grace: said.Grace, platform: said.ID, waits: said.Waits, surface: said.Platform,
		asker:  approvals.Asker{ID: said.From.ID, Name: said.From.Name, Chat: said.ChatType},
		byline: byline{author: author, typed: said.Typed, written: said.Written, chat: true}})
}

// The text a session keeps for a message its writer took back in a chat app
const retracted = "[The user took this message back, so what it said is gone.]"

// Takes back a message a user sent the session from a chat app, by the app's id for it. A message that still waits, in the queue or as
// a steer for the reply, is removed before the agent reads it. A message the agent read keeps its place, and its text and attachments
// are replaced by a line saying it was taken back, in the session and in every copy, which the session windows then show. Reworded
// lists the lines the session was shown that quoted the message inside other messages, each with its replacement text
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
		// A correction of the message that no step read yet is taken back too, and the stopped step starts again without it
		a.retractRedirect(r, id)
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
	settings := a.settings(r)
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, message := range changed {
		r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Changed{Changed: a.showMessage(settings, message)}})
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
		// The state when following starts: the session status, a running reply, and anything waiting on the user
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
				// A session the agent closed sends nothing more. Holding it again later starts a separate run
				if !a.holds(r) {
					return
				}
			case event, ok := <-events:
				if !ok {
					return
				}
				told, is := chatEvent(event)
				// The reply's progress and the model that served it go with its messages, its tool calls and the outcome for a message
				// sent meanwhile
				if is && (told.Message != 0 || len(told.Calls) > 0 || told.Taken != "") {
					r.mu.Lock()
					told.Step, told.Steps = r.step, r.steps
					told.Model, told.Served = r.modelsAsked()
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

// Mark that starts an agent warning in its notices
const warningMark = "⚠"

// The tip a chat shows the first time a user's message sent while the agent worked was queued, read at the next step, corrected the reply
// or stopped it. Each tip explains how /busy changes the handling of such a message
var busyTips = map[string]string{
	gateway.TakenQueued: "💡 Tip: your message was queued rather than interrupting the reply. Send /busy " + agentconfig.BusyInterrupt +
		" to make new messages interrupt the reply right away, or /busy status to see the current mode. This tip shows once.",
	gateway.TakenSteered: "💡 Tip: your message was added to the current reply and is read at its next step, rather than stopping it. Send /busy " +
		agentconfig.BusyInterrupt + " or /busy " + agentconfig.BusyQueue + " to change that, or /busy status to see the current mode. " +
		"This tip shows once.",
	gateway.TakenStopping: "💡 Tip: the reply was stopped to answer you. Send /busy " + agentconfig.BusyQueue +
		" to make new messages wait for the reply, /busy " + agentconfig.BusySteer + " to have them read at its next step, or /busy " +
		"status to see the current mode. This tip shows once.",
	gateway.TakenRedirected: "💡 Tip: your message corrected the reply while it was being written, and the work it finished stays. Send " +
		"/stop to end the reply, /busy " + agentconfig.BusyQueue + " to make new messages wait for a reply of their own, or /busy status " +
		"to see the current mode. This tip shows once.",
}

// Whether a turn ended on the exit of a session that no longer fits the model's context window, however much it was shortened: its
// compressions spent or timed out
func exhaustedExit(exit string) bool {
	return strings.HasPrefix(exit, agentfailure.ExitCompressionSpent) || strings.HasPrefix(exit, agentfailure.ExitCompressionTimeout)
}

// The chat event for an event in its session, false when a chat does not show that event
func chatEvent(event *agentv1.WatchResponse) (gateway.Event, bool) {
	switch e := event.GetEvent().(type) {
	case *agentv1.WatchResponse_Message:
		calls := chatCalls(e.Message)
		var reasoning string
		if e.Message.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && !e.Message.GetRemoved() {
			reasoning = strings.TrimSpace(cmp.Or(e.Message.GetShownReasoning(), e.Message.GetReasoning()))
		}
		text := cmp.Or(e.Message.GetShown(), e.Message.GetText())
		if notes := e.Message.GetCommentary(); len(notes) > 0 && len(e.Message.GetToolCalls()) > 0 {
			text = strings.Join(notes, "\n\n")
		}
		if e.Message.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || strings.TrimSpace(text) == "" || e.Message.GetId() == 0 {
			return gateway.Event{Calls: calls, Reasoning: reasoning}, len(calls) > 0
		}
		return gateway.Event{Message: e.Message.GetId(), Text: text, Interim: len(e.Message.GetToolCalls()) > 0,
			Calls: calls, Reasoning: reasoning}, true
	case *agentv1.WatchResponse_Turn:
		// A turn that failed because its session no longer fits the model moves the chat to a new session, once the failure was told
		return gateway.Event{Exhausted: true}, exhaustedExit(e.Turn.GetExit())
	case *agentv1.WatchResponse_Delta:
		if e.Delta.GetText() == "" && !e.Delta.GetRestart() {
			return gateway.Event{}, false
		}
		return gateway.Event{Delta: e.Delta.GetText(), Restart: e.Delta.GetRestart()}, true
	case *agentv1.WatchResponse_State:
		return gateway.Event{Standing: &gateway.Standing{Model: e.State.GetModel(), Used: e.State.GetContextUsed(),
			Window: e.State.GetContextMax()}}, true
	case *agentv1.WatchResponse_Notice:
		// The outcome for a message sent while the agent worked is passed on as an outcome, and the chat words it following its settings
		switch {
		case strings.TrimSpace(e.Notice) == "":
			return gateway.Event{}, false
		case e.Notice == agentlaunch.Queued:
			return gateway.Event{Taken: gateway.TakenQueued, Tip: busyTips[gateway.TakenQueued]}, true
		case e.Notice == agentlaunch.Stopping:
			return gateway.Event{Taken: gateway.TakenStopping, Tip: busyTips[gateway.TakenStopping]}, true
		case e.Notice == agentlaunch.Redirected:
			return gateway.Event{Taken: gateway.TakenRedirected, Tip: busyTips[gateway.TakenRedirected]}, true
		case strings.HasPrefix(e.Notice, agentlaunch.Steered):
			return gateway.Event{Taken: gateway.TakenSteered, Tip: busyTips[gateway.TakenSteered]}, true
		}
		failed := strings.HasPrefix(e.Notice, agentlaunch.Failed)
		// A command note opens with the command exactly as typed (echo) and is short, and so is the note that the reply stopped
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

// The tool calls a transcript message starts or ends, in the form a chat receives them: the calls an agent message makes, or the call a
// tool result ends
func chatCalls(message *sessionsv1.Message) []gateway.Call {
	if message.GetRemoved() {
		return nil
	}
	switch message.GetRole() {
	case sessionsv1.Role_ROLE_ASSISTANT:
		var calls []gateway.Call
		for _, call := range message.GetToolCalls() {
			// A call through tool search is reported under the tool it runs
			call = tools.Shown(call)
			calls = append(calls, gateway.Call{ID: call.GetId(), Tool: call.GetName(), Arguments: cmp.Or(call.GetShown(), call.GetArguments())})
		}
		return calls
	case sessionsv1.Role_ROLE_TOOL:
		return []gateway.Call{{ID: message.GetToolCallId(), Tool: message.GetToolName(), Ended: true, Failed: message.GetFailed()}}
	}
	return nil
}

// The waiting approval prompts, in the form a chat shows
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

// The unanswered questions the agent waits on, in the form a chat asks them. nil once no question is left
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

// Stops the running reply in the session. A session the agent does not hold has no reply to stop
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

// Answers the approval prompt with the given id, using one of the choices it takes
func (c Chats) Approve(_ context.Context, session, id, choice string) error {
	var err error
	if choice == approvals.Deny {
		_, err = c.Agent.Deny(session, approvals.Answer{ID: id})
	} else {
		_, err = c.Agent.Approve(session, approvals.Answer{ID: id, Choice: choice})
	}
	return err
}

// ApproveCard answers the approval prompt of the card when the authority check allows the answer.
func (c Chats) ApproveCard(_ context.Context, session, id, choice, by string, may func(approvals.Authority) bool) error {
	_, err := c.Agent.ApproveCard(session, approvals.Answer{ID: id, Choice: choice, By: by}, may)
	return err
}

// RestrictCard updates whether a card's prompt is restricted from answering.
func (c Chats) RestrictCard(session, id string, restricted bool) {
	c.Agent.approvals.Restrict(session, id, restricted)
}

// ObserveCard registers a settlement callback for the waiting card prompt.
func (c Chats) ObserveCard(session, id string, observe func(reason string)) bool {
	return c.Agent.approvals.ObserveSettle(session, id, observe)
}

// Answers one question in the set the agent asked. A command that asked the question continues in the chat request's language
func (c Chats) Answer(ctx context.Context, session, set, question string, values []string) error {
	_, err := c.Agent.Answer(ctx, session, set, question, values)
	return err
}

// Ends the session a chat leaves for the next one. Its reply stops, it ends for the given reason in the form its hooks know, their
// messages go to the next session, and on_session_reset hears about both
func (c Chats) Leave(ctx context.Context, left, next, reason string) error {
	return c.Agent.leaveFor(ctx, left, next, reason, hooks.StopNewSession)
}

// Takes the session up in this process so a chat app can continue in it. Refused with *sessions.Elsewhere while another icebath runs it
func (c Chats) Hold(_ context.Context, session string) error {
	_, err := c.Agent.run(session)
	return err
}

// Releases the session this process runs once the command running in it has sent its note, so another icebath may take it up. Its
// windows keep viewing it. Does nothing when this process does not run the session
func (c Chats) Release(_ context.Context, session string) error {
	if r := c.Agent.here(session); r != nil {
		r.released.Store(true)
	}
	return nil
}

// Releases the session this process runs now, so another icebath or a window may take it up. Does nothing when this process does not
// run the session
func (c Chats) Drop(_ context.Context, session string) error {
	if r := c.Agent.here(session); r != nil {
		c.Agent.close(r, "")
	}
	return nil
}

// End ends a session now because its window starts a new session, and returns the messages that its hooks have for the user. The
// replacement session refers to it in its first message, and on_session_reset then hears about both.
func (a *Agent) End(ctx context.Context, id string) ([]string, error) {
	return a.end(ctx, id, "", sessions.EndNewSession, hooks.StopNewSession)
}

// end ends a session for the boundary reason given and returns the messages that its hooks have for the user. When this process runs
// the session, it stops the reply and stops running the session. When another process runs it, that process ends it. When no process
// runs it, the store marks it ended. next is the replacement session, empty when it does not exist yet. Ending a session that ended
// before changes nothing: its hooks hear about the end once, and the store keeps the first end.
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

// Ends the session left for the next one, for the given boundary reason. When this process runs the session, it stops the reply and
// releases the session. When another process runs it, that process ends it. When no process runs it, the store ends it. Its hooks hear
// the end, their messages go to the next session, and on_session_reset hears about both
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
