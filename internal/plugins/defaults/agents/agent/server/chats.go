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

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/images"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentfailure "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// chatImageLimit is the maximum chat image size sent inline. Larger images are referenced by path.
const chatImageLimit = 20 << 20

// heldEvery is the interval for checking whether a followed session is still owned by this process.
const heldEvery = 15 * time.Second

// Chats exposes the Agent to chat gateway integrations using a pointer so closing the gateway host does not close the agent.
type Chats struct {
	Agent *Agent
}

// Chats returns a Chats adapter for the Agent.
func (a *Agent) Chats() Chats {
	return Chats{Agent: a}
}

// Platforms returns nil because the agent has no built-in chat platforms.
func (Chats) Platforms(*config.Config) []gateway.Platform { return nil }

// Send routes an incoming chat message into the session (running commands, queuing/steering/interrupting, and attaching images).
// Command listings are filtered to chat-allowed commands, and bare pick commands prompt via chat questions.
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
			log.Warn().Str("session", session).Str("type", kind).Err(err).Msg("Unsupported chat image format, omitting image")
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
	// This normalizes the chat sender as the turn author. A message an integration sent into the chat's session is the
	// integration's, so no client and no model request shows it as something the person wrote.
	author, _ := tools.CleanAuthor(said.From.ID, said.From.Name, said.From.Bot, 0, "")
	if said.By != "" {
		author, _ = tools.CleanAuthor("", said.By, true, 0, "")
	}
	// Forward voice flags and preserve the user's raw typed text for titling, @-attachments, display, hooks, and memory.
	// A redelivered message is taken once (its request keys the admission), and its retained attachments and source are kept with it
	// (chatinputs.go). Only an integration sends a chat message that waits behind active work (gateway.Inject, a bridge's wake), so its
	// turn lets the session's background work finish (forks.go awaitForks).
	err := c.Agent.wrote(ctx, session, writing{text: said.Text, voice: said.Spoken, interrupted: said.Cut, known: known, answered: answered,
		commands: said.Commands, picks: true, media: media, grace: said.Grace, platform: said.ID, waits: said.Waits, injected: said.Waits,
		surface: said.Platform, asker: approvals.Asker{ID: said.From.ID, Name: said.From.Name, Chat: said.ChatType}, stand: standing{chat: true, admin: said.Admin, guarded: said.Guarded}, request: said.Request,
		byline: byline{author: author, typed: said.Typed, written: said.Written, chat: true, input: chatInputOf(said)}})
	if errors.Is(err, errRetried) {
		return gateway.ErrTaken
	}
	return err
}

// retracted replaces the text of a read message when retracted on a chat platform.
const retracted = "[Message retracted by the user.]"

// Retract removes a queued, steering, or redirecting message before it is read, or replaces an already-read message's text
// with retracted and updates quoted references using reworded, publishing change events to watchers.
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
		// Also retract any unread redirect message and restart the interrupted step without it.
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

// Follow streams gateway events for a session until the context ends, the agent releases the session, or the watcher lags.
// Claims ownership if hold is true, or returns nil if the session is not currently active here.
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
	busy, quiet := r.busy, r.quiet
	// turning is set once a turn of the busy stretch has started, so each further one is a reply that begins behind another. A
	// turn in progress has an ID, which its end clears, and the chat is told what that turn answers as it was told at its start.
	turning := r.busy && r.turnID != ""
	answers, unasked := r.turnAnswers, r.turnUnasked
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
		// Emit initial session standing, busy state, pending approvals, and questions.
		if standing.Standing != nil && !tell(standing) {
			return
		}
		if busy && !tell(gateway.Event{Busy: true, Quiet: quiet}) {
			return
		}
		if turning && !tell(gateway.Event{Turn: true, Quiet: quiet, Answers: answers, Unasked: unasked}) {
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
				// Stop streaming once the agent no longer owns the session.
				if !a.holds(r) {
					return
				}
			case event, ok := <-events:
				if !ok {
					return
				}
				// Each turn is a reply of its own in the chat, held to the message it answers: the worker runs the waiting messages
				// back to back and says busy and idle only around all of them, so the chat learns from the turn's start where one
				// reply ends and the next begins. A quiet wakeup shows only its final reply, and the busy event carried the mark of
				// the job a starting worker takes first: a first turn under another mark begins the reply again under its own.
				if started := event.GetTurnStarted(); started != nil {
					if !turning && started.GetQuiet() != quiet && !tell(gateway.Event{Busy: true, Quiet: started.GetQuiet()}) {
						return
					}
					next := turning
					turning, quiet = true, started.GetQuiet()
					if !tell(gateway.Event{Turn: true, Next: next, Quiet: quiet, Answers: started.GetAnswers(), Unasked: started.GetUnasked()}) {
						return
					}
					continue
				}
				told, is := chatEvent(event)
				switch {
				case told.Busy:
					r.mu.Lock()
					told.Quiet = r.quiet
					r.mu.Unlock()
					quiet, turning = told.Quiet, false
				case told.Idle:
					quiet, turning = false, false
				case told.Failed:
					// The gateway holds bot messages in the chat after a billing or sign-in failure, until the limit lifts when known.
					r.mu.Lock()
					told.Failure, told.Resets = string(r.failedWhy), r.failedUntil
					r.mu.Unlock()
				}
				// Attach step counts and model info to message, tool call, and intake events.
				if is && (told.Message != 0 || len(told.Calls) > 0 || told.Taken != "") {
					r.mu.Lock()
					told.Step, told.Steps = r.step, r.steps
					told.Model, told.Served = r.modelsAsked()
					// A reply to a turn the agent started itself, such as a finished process or a delegation result, may stay silent.
					told.Machinery = told.Message != 0 && r.started != ""
					r.mu.Unlock()
				}
				// A finished tool call carries the files it made for the person, which the chat sends when the reply does not.
				for i := range told.Calls {
					if call := &told.Calls[i]; call.Ended && !call.Failed {
						call.Made, call.Voice = r.madeBy(call.ID)
					}
				}
				// When the reply finishes, attach the closing summary line.
				if is && told.Idle {
					told.Summary = a.closingLine(ctx, r.sessionID())
				}
				if is && !tell(told) {
					return
				}
			}
		}
	})
	// Do not start following if the agent is shutting down.
	if !started {
		r.mu.Lock()
		delete(r.watchers, events)
		r.mu.Unlock()
		return nil, nil
	}
	return out, nil
}

// Marks a chat app shows before a warning and before a failure or a refusal, as the server's own words in a chat.
const (
	warningMark = "⚠ "
	failureMark = "✗ "
)

// chatNotice maps a typed notice to the event the chat gateway acts on: an acknowledgement of a busy message with its one-time tip, a
// failure or a refusal the chat sees marked, a warning a chat's quiet setting may hide, and the short answer of a command, which the
// chat deletes after a while.
func chatNotice(notice *agentv1.Notice) (gateway.Event, bool) {
	text := notice.GetText()
	switch notice.GetKind() {
	case agentv1.NoticeKind_NOTICE_KIND_QUEUED:
		return gateway.Event{Taken: gateway.TakenQueued, Tip: queuedTip}, true
	case agentv1.NoticeKind_NOTICE_KIND_STOPPING:
		return gateway.Event{Taken: gateway.TakenStopping, Tip: stoppingTip}, true
	case agentv1.NoticeKind_NOTICE_KIND_REDIRECTED:
		return gateway.Event{Taken: gateway.TakenRedirected, Tip: redirectedTip}, true
	case agentv1.NoticeKind_NOTICE_KIND_STEERED:
		return gateway.Event{Taken: gateway.TakenSteered, Tip: steeredTip}, true
	}
	if strings.TrimSpace(text) == "" {
		return gateway.Event{}, false
	}
	switch notice.GetKind() {
	case agentv1.NoticeKind_NOTICE_KIND_FAILED:
		return gateway.Event{Notice: failureMark + text, Failed: true, Warning: true}, true
	case agentv1.NoticeKind_NOTICE_KIND_WARNING:
		return gateway.Event{Notice: warningMark + text, Warning: true}, true
	case agentv1.NoticeKind_NOTICE_KIND_REFUSED:
		// A refused command's notice is the command line, a blank line and the refusal (answeredText): the mark goes before the refusal.
		if notice.GetCommand() != "" {
			return gateway.Event{Notice: strings.Replace(text, "\n\n", "\n\n"+failureMark, 1), Short: true}, true
		}
		return gateway.Event{Notice: failureMark + text, Failed: true, Warning: true}, true
	case agentv1.NoticeKind_NOTICE_KIND_ANSWERED:
		return gateway.Event{Notice: text, Short: true}, true
	}
	return gateway.Event{Notice: text}, true
}

// Tips the gateway sends to a chat the first time a busy-input outcome happens there, explaining how /busy controls message handling.
const (
	queuedTip = "💡 Tip: your message was queued rather than interrupting the reply. Send /busy " + agentconfig.BusyInterrupt +
		" to make new messages interrupt the reply right away, or /busy status to see the current mode. This tip shows once."
	steeredTip = "💡 Tip: your message was added to the current reply and will be read at the next step, rather than stopping it. Send /busy " +
		agentconfig.BusyInterrupt + " or /busy " + agentconfig.BusyQueue + " to change that, or /busy status to see the current mode. " +
		"This tip shows once."
	stoppingTip = "💡 Tip: the reply was stopped to handle your message. Send /busy " + agentconfig.BusyQueue +
		" to make new messages wait for the reply, /busy " + agentconfig.BusySteer + " to have them read at the next step, or /busy " +
		"status to see the current mode. This tip shows once."
	redirectedTip = "💡 Tip: your message corrected the active reply without discarding completed work. Send " +
		"/stop to end the reply, /busy " + agentconfig.BusyQueue + " to queue new messages, or /busy status " +
		"to see the current mode. This tip shows once."
)

// exhaustedExit reports whether a turn ended due to context overflow after exhausting compaction.
func exhaustedExit(exit string) bool {
	return strings.HasPrefix(exit, agentfailure.ExitCompressionSpent) || strings.HasPrefix(exit, agentfailure.ExitCompressionTimeout)
}

// chatEvent converts a WatchResponse into a gateway.Event, returning false if not shown in chat.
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
		// Signal chat exhaustion when a turn stops because the context no longer fits the model.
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
		if strings.TrimSpace(e.Notice) == "" {
			return gateway.Event{}, false
		}
		return gateway.Event{Notice: e.Notice}, true
	case *agentv1.WatchResponse_Noted:
		return chatNotice(e.Noted)
	case *agentv1.WatchResponse_Stopped:
		// A stop cuts the reply. Its words are short unless icebath stopped it by stopping itself and says what to do next.
		return gateway.Event{Notice: e.Stopped.GetNotice(), Cut: true, Short: !haltedByIcebath(e.Stopped.GetCause())}, true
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

// chatCalls extracts started or completed tool calls from a transcript message.
func chatCalls(message *sessionsv1.Message) []gateway.Call {
	if message.GetRemoved() {
		return nil
	}
	switch message.GetRole() {
	case sessionsv1.Role_ROLE_ASSISTANT:
		var calls []gateway.Call
		for _, call := range message.GetToolCalls() {
			// Report tool-search invocations under the target tool name.
			call = tools.Shown(call)
			calls = append(calls, gateway.Call{ID: call.GetId(), Tool: call.GetName(), Arguments: cmp.Or(call.GetShown(), call.GetArguments())})
		}
		return calls
	case sessionsv1.Role_ROLE_TOOL:
		return []gateway.Call{{ID: message.GetToolCallId(), Tool: message.GetToolName(), Ended: true, Failed: message.GetFailed()}}
	}
	return nil
}

// chatApprovals converts pending approval prompts into gateway.Approval values.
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

// chatQuestions converts unanswered questions into gateway.Questions, returning nil when none remain.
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

// Stop cancels the active reply in a session if this process owns it.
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

// Approve resolves an approval prompt with the given choice.
func (c Chats) Approve(ctx context.Context, session, id, choice string) error {
	var err error
	if choice == approvals.Deny {
		_, err = c.Agent.Deny(session, approvals.Answer{ID: id})
	} else {
		_, err = c.Agent.Approve(ctx, session, approvals.Answer{ID: id, Choice: choice})
	}
	return err
}

// ApproveCard answers the card's approval prompt when the authority check allows the answer.
func (c Chats) ApproveCard(_ context.Context, session, id, choice, by string, may func(approvals.Authority) bool) error {
	_, err := c.Agent.ApproveCard(session, approvals.Answer{ID: id, Choice: choice, By: by}, may)
	return err
}

// RestrictCard updates whether a card's prompt is restricted from answering.
func (c Chats) RestrictCard(session, id string, restricted bool) {
	if r := c.Agent.serving(c.Agent.ctx, session); r != nil {
		session = r.sessionID()
	}
	c.Agent.approvals.Restrict(session, id, restricted)
}

// ObserveCard registers a settlement callback for the waiting card prompt.
func (c Chats) ObserveCard(session, id string, observe func(reason string)) bool {
	if r := c.Agent.serving(c.Agent.ctx, session); r != nil {
		session = r.sessionID()
	}
	return c.Agent.approvals.ObserveSettle(session, id, observe)
}

// Answer submits values for a question in the active question set.
func (c Chats) Answer(ctx context.Context, session, set, question string, values []string) error {
	_, err := c.Agent.Answer(ctx, session, set, question, values)
	return err
}

// Leave ends the left session for the next one, forwards hook messages to next, and fires on_session_reset.
func (c Chats) Leave(ctx context.Context, left, next, reason string) error {
	return c.Agent.leaveFor(ctx, left, next, reason, hooks.StopNewSession)
}

// Hold claims ownership of session in this process, returning *sessions.Elsewhere if owned by another process.
func (c Chats) Hold(_ context.Context, session string) error {
	_, err := c.Agent.run(session)
	return err
}

// Release marks the session to be released once the current command completes.
func (c Chats) Release(_ context.Context, session string) error {
	if r := c.Agent.here(session); r != nil {
		r.released.Store(true)
	}
	return nil
}

// Drop immediately closes and releases the session from this process.
func (c Chats) Drop(_ context.Context, session string) error {
	if r := c.Agent.here(session); r != nil {
		c.Agent.close(r, "")
	}
	return nil
}

// End terminates a session for a new-session reset and returns user-facing hook messages.
func (a *Agent) End(ctx context.Context, id string) ([]string, error) {
	return a.end(ctx, id, "", sessions.EndNewSession, hooks.StopNewSession)
}

// endUnheld ends, for a client that asked to, a session no run of this process holds. A kanban worker's transcript is the board's
// alone and is refused. The session is claimed for this process before anything else happens to it, so one another live process
// runs is refused with where it runs, and none of its end hooks fire here. held reports that a run took the session meanwhile,
// which ends it by the rules of a held session instead.
func (a *Agent) endUnheld(ctx context.Context, id string) (messages []string, held bool, err error) {
	store, err := a.store()
	if err != nil {
		return nil, false, err
	}
	// A lineage read that fails must never lock an ordinary session out, so the end goes on unclassified and the failure is logged.
	if owned, err := sessions.KanbanOwned(ctx, store, id); err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Could not tell whether the session is a kanban worker's transcript, " +
			"so the end goes on unclassified")
	} else if owned {
		return nil, false, connect.NewError(connect.CodeFailedPrecondition, sessions.KanbanRefusal(id).Error())
	}
	// Serialize with take and release, so the claim below is never dropped under a run that opens the session meanwhile.
	unlock := a.life.owning.lock(id)
	defer unlock()
	if a.here(id) != nil {
		return nil, true, nil
	}
	ctx = context.WithoutCancel(ctx)
	if err := store.Own(ctx, id); err != nil {
		if errors.Is(err, sessions.ErrNoProcess) {
			return nil, false, connect.NewError(connect.CodeFailedPrecondition, "This icebath could not register itself as a running "+
				"process, so it can't end sessions. Check that the settings folder is writable.")
		}
		return nil, false, err
	}
	messages = a.endSession(ctx, id, sessions.EndNewSession, "")
	err = store.End(ctx, id, sessions.EndNewSession)
	if released := store.Disown(ctx, id); released != nil && !errors.Is(released, sessions.ErrNotFound) {
		log.Warn().Str("session", id).Err(released).Msg("Failed to release session ownership")
	}
	if err != nil && !errors.Is(err, sessions.ErrNotFound) {
		return messages, false, err
	}
	return messages, false, nil
}

// end terminates a session for reason, stopping any local run or marking it ended in the store. Already-ended sessions are left unchanged.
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

// leaveFor ends left, routes hook messages to next, and fires on_session_reset.
func (a *Agent) leaveFor(ctx context.Context, left, next, reason, stop string) error {
	_, err := a.leftFor(ctx, left, next, reason, stop)
	return err
}
