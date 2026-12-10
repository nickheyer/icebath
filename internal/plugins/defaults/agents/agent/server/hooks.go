package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/memory"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentfailure "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/export"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/internal/trajectories"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Text a user message is stored as once a pre_llm_call hook refused it
const withheldPrompt = "[Message held back: one of your pre_llm_call hooks blocked it.]"

// Why a turn ends when a pre_llm_call hook refused its message, which the memory plugin reads to keep nothing of the turn
const blockedExit = "blocked_by_plugin_pre_llm_call"

// The reply that closes a turn which stopped on a tool result with nothing written after it, while the settings explain no endings
const pendingToolReply = "No reply: the turn stopped while a tool result was still pending. Send “continue” to let the model sum up."

// keepWithheld makes the user's message the row a pre_llm_call hook refused: the model reads that it was held back and never what was
// typed, which the row keeps for the transcript
func (a *Agent) keepWithheld(message *sessionsv1.Message) *sessionsv1.Message {
	message.Withheld, message.Text, message.Sent, message.Media = message.GetText(), withheldPrompt, "", nil
	return message
}

// What the hook points of a turn know of it, carried on the turn's context
type turning struct {
	hooks.Turn
	// What the user sent, as the hooks read it
	message string
	// Model calls of the turn so far, and the id of the last
	calls   int
	request string
	// The turn's replies are held back from the screen until the transform_llm_output hooks rewrote them
	held bool
	// Why the turn ended where it ended on its own terms, such as at the step limit. Empty for an answer, a failure or a stop
	exit string
	// Reply the turn ended with as the user was shown it, empty when it ended with none
	final string
	// Why the model stopped its last reply
	finish string
	// Model the turn ran on last, and the provider it is of
	model, provider string
	// A model request is in flight, so a stop now stops it
	calling bool
	// Row of the user message that started the turn, 0 while it stored none
	row int64
	// The turn answers a notice the session was given rather than a message the user sent
	notice bool
	// Who wrote the message the turn answers, zero when nothing named an author
	author tools.Author
	// Times the turn started a step again since the model last answered (restarts.go)
	restarts restarts
	// The answer reuses text the windows were already shown, which delivery settles in place of showing it again (empty.go)
	reused bool
	// Tool calls the turn attempted and those refused (tally.go)
	tally tally
	// Source the session came from, which the review of the turn reads
	source string
	// Names of the tools the turn offers
	offered []string
	// Data use limits of the content the turn handed its model so far, which every hook handed the turn's content is told
	uses []string
}

type turningKey struct{}

// Hooks' view of the turn the context runs, nil outside one
func turningOf(ctx context.Context) *turning {
	th, _ := ctx.Value(turningKey{}).(*turning)
	return th
}

// Starts the hooks' view of a turn: its task and turn ids on the context, so whatever fires inside the turn names them, and whether its
// replies are held back
func (a *Agent) beginTurn(ctx context.Context, r *run, settings *config.Config, session *sessionsv1.Session, surface, message string) (context.Context, *turning) {
	task := uuid.NewString()
	id := fmt.Sprintf("%s:%s:%s", cmp.Or(r.sessionID(), "session"), task, strs.Random(4))
	th := &turning{Turn: hooks.Turn{Session: r.sessionID(), Task: task, ID: id, Platform: surface, Cwd: session.GetDirectory()}, message: message,
		held: a.hooks.Holds(settings)}
	return th.bind(ctx), th
}

// Context naming the turn and its model call as they stand
func (th *turning) bind(ctx context.Context) context.Context {
	turn := th.Turn
	turn.Request, turn.DataUse = th.request, slices.Clone(th.uses)
	return context.WithValue(hooks.WithTurn(ctx, turn), turningKey{}, th)
}

// Runs the pre_llm_call hooks on the user's message as the user wrote it, the history ending with the message as the model is sent it
// (told): why the first that refused it did, the context the others give the turn, and what they have to tell, such as the memories
// recalled for it
func (a *Agent) preLLM(ctx context.Context, r *run, settings *config.Config, th *turning, history []*sessionsv1.Message, model,
	told string, uses []string) (block, extra string, notices []string) {
	if !a.hooks.Has(settings, hooks.PreLLMCall) {
		return "", "", nil
	}
	shown := sent(history)
	sent := hooks.Messages(shown)
	// A row the session keeps from the transcript, such as a nudge or guidance, says so, which a hook looking for the user's last message reads
	for i, m := range shown {
		if display := m.GetDisplay(); display != "" {
			sent[i]["display"] = display
		}
		if category := m.GetCategory(); category != "" {
			sent[i]["category"] = category
		}
	}
	sent = append(sent, map[string]any{"role": "user", "content": told})
	var parent *string
	if c := r.subagent(); c != nil {
		parent = hooks.Optional(c.owner)
	}
	// The sender is the author of the message this turn answers, never whoever wrote last in its chat
	return a.hooks.PreLLMCall(ctx, settings, hooks.Prompt{Session: th.Session, Task: th.Task, Turn: th.ID, Message: th.message,
		History: sent, First: len(history) == 0, Model: model, Platform: th.Platform, Parent: parent, Sender: hooks.Optional(th.author.ID),
		SenderName: th.author.Name, SenderBot: th.author.Bot, DataUse: dataUse(uses, contexts.DataUse(shown))})
}

// Hands over the chat apps, which say where a session's chat is and what an app shows, as the turns of a chat's session need it
func (a *Agent) Hears(chats *gateway.Registry) {
	a.chats = chats
}

// Puts the reply a turn ends with as the user is shown it: without the recalled memory it repeats, then what the transform_llm_output
// hooks make of it, the model's own words kept for the model. The withheld notice in place of a held reply whose hooks all failed, and a
// held reply shows none of the notes the model wrote between its steps. It gives the reply as the hooks were handed it when they rewrote
// it, empty for a held reply, and whether they did
func (a *Agent) transform(ctx context.Context, settings *config.Config, message *sessionsv1.Message) (original string, changed bool) {
	th := turningOf(ctx)
	if th.held {
		message.Commentary = nil
	}
	text := message.GetText()
	if unfenced := memory.Unfenced(text); unfenced != text {
		if message.Sent == "" {
			message.Sent = text
		}
		text, message.Text = unfenced, unfenced
	}
	if text == "" || ctx.Err() != nil {
		return "", false
	}
	shown, changed := a.hooks.TransformReply(ctx, settings, hooks.Reply{Text: text, Session: th.Session, Model: th.model, Platform: th.Platform,
		Turn: th.ID, DataUse: th.dataUse()}, th.held)
	if changed {
		if message.Sent == "" {
			message.Sent = text
		}
		message.Text = shown
		if !th.held {
			original = text
		}
	}
	th.final = message.GetText()
	return original, changed
}

// transformHeld rewrites a reply of a held turn that is not the reply the turn ends with, such as an answer it holds back while it checks
// its work, through the transform_llm_output hooks, so the windows show none of its words the hooks did not see first. The reply the turn
// ends with stays as it was
func (a *Agent) transformHeld(ctx context.Context, settings *config.Config, th *turning, message *sessionsv1.Message) {
	final := th.final
	a.transform(ctx, settings, message)
	th.final = final
}

// Appends the reply the turn ends with, as the user is shown it. The settlement of the turn's claim keeps whether the hooks rewrote it
func (a *Agent) answer(ctx context.Context, store sessions.Store, r *run, settings *config.Config, message *sessionsv1.Message) error {
	original, changed := a.transform(ctx, settings, message)
	r.mu.Lock()
	if c := r.claimed; c != nil {
		c.kept.transformed, c.kept.original = changed, original
	}
	r.mu.Unlock()
	a.footed(ctx, r, settings, message)
	a.explain(ctx, r, settings, message)
	return a.append(store, r, message)
}

// Hooks of a turn's end: post_llm_call when it ended with a reply and was not stopped, then on_session_end however it ended. The session
// keeps the reply the turn ended with, whether it used up every model call it may make, and the turn itself where a stop ended it
func (a *Agent) endTurn(ctx context.Context, r *run, settings *config.Config, th *turning, err error) {
	interrupted := ctx.Err() != nil
	ctx = context.WithoutCancel(ctx)
	// The usage deltas of the turn's model calls land before the turn's end is told, so the hooks and every read after the turn find
	// them in the session counters. A drain that runs out of time lets the end go on
	if store, serr := a.store(); serr == nil {
		store.FlushUsage(ctx, sessions.UsageFlushWait)
	}
	failed := err != nil && !interrupted
	cause := fault.CauseUnknown
	if failed && errors.Is(err, fault.ErrPersistence) {
		cause = fault.CauseOf(err)
	}
	a.closeTail(ctx, r, settings, th, interrupted, failed)
	// What stopped the turn names who stopped it: a stop with no cause while icebath closes is its shutdown
	r.mu.Lock()
	halt := r.halt
	r.mu.Unlock()
	if halt == "" && a.ctx.Err() != nil {
		halt = hooks.StopShutdown
	}
	// Why the turn ended where it ended on its own terms stands over the words of a failure, such as a turn that ended past its restarts
	reason := th.exit
	switch {
	case interrupted && th.calling:
		reason = interruptedReason(halt)
	case interrupted:
		reason = haltReason(halt)
	case failed && reason == "":
		// The exit quotes the error, so it is masked as the turn's failure is told
		reason = maskedFailure(r.profileName(), failedExit(err, th.calls))
	case reason == "":
		reason = fmt.Sprintf("text_response(finish_reason=%s)", cmp.Or(th.finish, "stop"))
	}
	// An exit that is a failure in its own right fails the turn, such as one that stopped on a pending tool result. An advisory one keeps
	// how the turn ended
	if verdict, ok := agentfailure.ExitOf(reason); ok && verdict.Fails && !interrupted {
		failed = true
	}
	a.logExit(r, th, reason, interrupted)
	r.mu.Lock()
	r.final = ""
	if !interrupted && !failed {
		r.final = th.final
	}
	r.usedUp = th.exit == agentfailure.ExitBudget || strings.HasPrefix(th.exit, agentfailure.ExitSteps)
	r.turnExit = reason
	// The turn a stop ended is kept for what tells the hooks of the stop (stopped.go)
	if interrupted {
		r.severed = th.Turn
	}
	// The settlement of the turn's claim keeps what the turn was and what the store said went wrong
	if c := r.claimed; c != nil {
		c.kept.turn, c.kept.cause = th, cause
	}
	r.mu.Unlock()
	// The memory plugin's review cadence decides once for every turn, before the turn's end hooks act on it
	var review *hooks.ReviewSignals
	if a.memory != nil && a.memory.Host() != nil {
		if signals, ok := a.memory.Host().Review(settings, th.Session, th.source, th.offered); ok {
			review = &signals
		}
	}
	if th.final != "" && !interrupted && a.hooks.Has(settings, hooks.PostLLMCall) {
		var history []map[string]any
		uses := th.dataUse()
		if store, serr := a.store(); serr == nil {
			if messages, merr := store.Messages(ctx, r.sessionID(), sessions.Model); merr == nil {
				shown := sent(messages)
				history, uses = hooks.Messages(shown), dataUse(uses, contexts.DataUse(shown))
			}
		}
		a.hooks.Fire(ctx, settings, hooks.Answered{Session: th.Session, Task: th.Task, Turn: th.ID, Message: th.message, Response: th.final, History: history,
			Model: th.model, Provider: th.provider, Platform: th.Platform, Review: review, DataUse: uses})
	}
	// A turn at its step limit did not complete, whatever it answered there
	completed := th.final != "" && !failed && !interrupted && th.exit != agentfailure.ExitBudget && !strings.HasPrefix(reason, agentfailure.ExitSteps) &&
		!strings.HasPrefix(reason, agentfailure.ExitTruncated) && !strings.HasPrefix(reason, agentfailure.ExitCallDropped)
	a.hooks.Fire(ctx, settings, hooks.TurnEnded{Session: th.Session, Task: th.Task, Turn: th.ID, Completed: completed, Failed: failed,
		Interrupted: interrupted, Reason: reason, Model: th.model, Platform: th.Platform})
	a.keepTrajectory(ctx, r, settings, th.model, completed)
}

// closeTail closes the transcript of a turn that ends on a tool result, so the next user message never follows one. A stopped turn ends
// with the hidden interrupted reply. A turn that wrote nothing after its tool results while nothing stopped it or failed ended on a
// pending tool result: it fails with that exit, and its reply, told through the reply hooks, says so and how to go on. A failed turn whose
// claim settles is closed by the ledger's boundary, in the words that say what of it may have run, and any other failed turn with the
// hidden reply
func (a *Agent) closeTail(ctx context.Context, r *run, settings *config.Config, th *turning, interrupted, failed bool) {
	store, err := a.store()
	if err != nil {
		return
	}
	messages, err := store.Messages(ctx, r.sessionID(), sessions.Model)
	if err != nil {
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not read how the turn left the transcript")
		return
	}
	r.mu.Lock()
	claimed := r.claimed != nil
	r.mu.Unlock()
	var closing *sessionsv1.Message
	switch {
	case interrupted:
		closing = contexts.Close(messages, "", true)
	case !failed && th.final == "":
		text := pendingToolReply
		if settings.GetBool(agentconfig.ExplainEndings) {
			text = agentfailure.Explain(agentfailure.ExitPending, fault.CauseUnknown, th.model)
		}
		if closing = contexts.Close(messages, text, false); closing != nil {
			th.exit = agentfailure.ExitPending
			original, changed := a.transform(ctx, settings, closing)
			r.mu.Lock()
			if c := r.claimed; c != nil {
				c.kept.transformed, c.kept.original = changed, original
			}
			r.mu.Unlock()
		}
	case failed && !claimed:
		closing = contexts.Close(messages, "", false)
	}
	if closing == nil {
		return
	}
	if err := a.append(store, r, closing); err != nil {
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not close the turn that ended on a tool result")
	}
}

// Saves the trajectory of the session as the turn leaves it while the session's settings save them: its messages headed by the tools it
// was offered, among the samples when the turn ended in an answer and among the failures otherwise. What went wrong is logged, and the turn
// goes on as it ended
func (a *Agent) keepTrajectory(ctx context.Context, r *run, settings *config.Config, model string, completed bool) {
	if a.trajectories == nil || !trajectories.Saving(settings) {
		return
	}
	id := r.sessionID()
	store, err := a.store()
	if err != nil {
		log.Warn().Str("session", id).Err(err).Msg("The session's trajectory could not be saved")
		return
	}
	transcripts, err := store.Export(ctx, &sessionsv1.ExportRequest{Filter: &sessionsv1.Filter{Profile: settings.Profile(), Ids: []string{id},
		IncludeHidden: true}})
	if err != nil || len(transcripts) == 0 {
		log.Warn().Str("session", id).Err(err).Msg("The session's trajectory could not be saved")
		return
	}
	transcript := transcripts[0]
	if err := a.trajectories.Turn(settings, transcript, export.Tools(a.tools, settings, transcript), cmp.Or(model, transcript.GetSession().GetModel()),
		completed); err != nil {
		log.Warn().Str("session", id).Err(err).Msg("The session's trajectory could not be saved")
	}
}

// failedExit returns why a failed turn ended, in on_session_end's words: a write the session store failed, a model request that never got
// an answer however often it was sent, otherwise the turn's full error after its last model call.
func failedExit(err error, calls int) string {
	if errors.Is(err, fault.ErrPersistence) {
		return agentfailure.ExitPersistence
	}
	// A session that can no longer be made to fit the model, such as one whose stream broke on an overflow after part of the reply came,
	// ends as one whose compressions are spent, so a chat moves on to a new session
	if errors.Is(err, contexts.ErrExhausted) {
		return agentfailure.ExitCompressionSpent
	}
	if _, ok := errors.AsType[*provider.APIError](err); ok {
		return agentfailure.ExitRetries
	}
	return agentfailure.ExitLocal + "(" + fmt.Sprintf("Error during local message processing after API call #%d: %s", calls, err) + ")"
}

// Ids and route of one model request of the turn, as the request hooks name it, its address as the settings write it, and the data use
// limits of its content, which its reply and its failure carry too
func (th *turning) requestOf(route provider.Route, request *provider.Request, started time.Time) hooks.Request {
	return hooks.Request{Task: th.Task, Turn: th.ID, ID: th.request, Session: th.Session, Platform: th.Platform, Model: request.Model,
		Provider: route.Provider, BaseURL: route.Shown(), Mode: string(route.Mode), Count: th.calls, Started: epoch(started),
		DataUse: slices.Clone(request.DataUse)}
}

// Where a reply streams, as every stream event names it, with the data use limits of what the turn's model read
func (th *turning) stream(route provider.Route, model string) hooks.Stream {
	return hooks.Stream{Turn: th.ID, Iteration: th.calls, Session: th.Session, Model: model, Provider: route.Provider, Surface: cmp.Or(th.Platform, "cli"),
		DataUse: th.dataUse()}
}

// Data use limits of the content the turn handed its model so far, nil outside a turn
func (th *turning) dataUse() []string {
	if th == nil {
		return nil
	}
	return slices.Clone(th.uses)
}

// Instant in seconds since the epoch, as the hooks take times
func epoch(t time.Time) float64 {
	return float64(t.UnixNano()) / 1e9
}

// Fires pre_api_request for one attempt of a model request as the attempt goes out, and writes the attempt to the logs folder first while
// the settings save model requests. A wire that sends the attempt over HTTP tells it once every request middleware changed it: the hooks
// read the body as it went, the messages and system prompt it carries, and what each middleware did to it. Any other wire is told before
// the attempt is sent, as the hooks view the request. It gives what the attempt calls once it ended: an attempt that never went out, as
// one a middleware refused or answered in its place, is told then as the hooks view it, before the hooks hear how it ended
func (a *Agent) preRequest(ctx context.Context, r *run, settings *config.Config, th *turning, route provider.Route, request *provider.Request,
	retries int, started time.Time) (told func()) {
	fire, dump := a.hooks.Has(settings, hooks.PreAPIRequest), settings.GetBool(agentconfig.DumpRequests)
	if !fire && !dump {
		return func() {}
	}
	var conversation []*sessionsv1.Message
	for _, m := range request.Messages {
		if m.GetRole() != sessionsv1.Role_ROLE_SYSTEM {
			conversation = append(conversation, m)
		}
	}
	chars := hooks.Chars(request.Messages)
	var limit *int
	if request.MaxTokens > 0 {
		limit = &request.MaxTokens
	}
	event := hooks.APIRequest{Request: th.requestOf(route, request, started), Message: th.message, History: hooks.Messages(conversation),
		Retries: retries, Messages: hooks.Messages(request.Messages), System: hooks.System(request.Messages), MessageCount: len(request.Messages),
		ToolCount: len(request.Tools), Tokens: r.pricing().estimate(request.Messages), Chars: chars, MaxTokens: limit, Trace: []any{},
		Body: hooks.RequestView(settings, request), Parameters: hooks.Parameters(request), Sent: request.Messages}
	viewed := func() {
		if fire {
			a.hooks.Fire(ctx, settings, event)
		}
		if dump {
			body, _ := json.Marshal(hooks.RequestView(settings, request))
			a.dumpRequest(r, route, provider.Sent{Route: route, Mode: route.Mode, Body: body, At: time.Now()}, "preflight", nil)
		}
	}
	if !transport.Exchanges(route) {
		viewed()
		return func() {}
	}
	// The attempt is told once: at the first send of it, a send the transport makes again of it being the same attempt, or once it ended
	var mu sync.Mutex
	done := false
	take := func() bool {
		mu.Lock()
		defer mu.Unlock()
		first := !done
		done = true
		return first
	}
	prior := request.Sending
	request.Sending = func(sent provider.Sent) {
		if take() {
			if fire {
				a.hooks.Fire(ctx, settings, sentEvent(settings, event, sent))
			}
			if dump {
				a.dumpRequest(r, route, sent, "preflight", nil)
			}
		}
		if prior != nil {
			prior(sent)
		}
	}
	return func() {
		if take() {
			viewed()
		}
	}
}

// The pre_api_request event of an attempt as it went out: the body every request middleware left, with secrets masked, the messages and
// the system prompt that body carries, and what each middleware did to it. A body that is no JSON object leaves the request as the hooks
// view it
func sentEvent(settings *config.Config, event hooks.APIRequest, sent provider.Sent) hooks.APIRequest {
	event.Trace = make([]any, 0, len(sent.Trace))
	for _, step := range sent.Trace {
		event.Trace = append(event.Trace, step)
	}
	var body map[string]any
	decoder := json.NewDecoder(bytes.NewReader(sent.Body))
	decoder.UseNumber()
	if decoder.Decode(&body) != nil || body == nil {
		return event
	}
	event.Body = hooks.Sanitize(settings, map[string]any{"method": http.MethodPost, "body": body})
	listed := wireMessages(body["messages"])
	if listed == nil {
		listed = wireMessages(body["input"])
	}
	if listed != nil {
		event.Messages = listed
	}
	if system := wireSystem(body, event.Messages); system != "" {
		event.System = system
	}
	return event
}

// The messages of a body as the wire lists them, nil for no list of messages
func wireMessages(value any) []map[string]any {
	listed, ok := value.([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(listed))
	for _, item := range listed {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// The system prompt a body carries as its wire puts it: the system field, the developer message, the instructions, else a leading system
// message. Empty for none
func wireSystem(body map[string]any, messages []map[string]any) string {
	if text := wireText(body["system"]); text != "" {
		return text
	}
	for _, m := range messages {
		if m["role"] == "developer" {
			if text := wireText(m["content"]); text != "" {
				return text
			}
		}
	}
	if text := wireText(body["instructions"]); text != "" {
		return text
	}
	if len(messages) > 0 && messages[0]["role"] == "system" {
		return wireText(messages[0]["content"])
	}
	return ""
}

// The text of a wire value: a string as it is, or the text parts of a list of content blocks joined
func wireText(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case []any:
		var parts []string
		for _, item := range v {
			switch part := item.(type) {
			case string:
				parts = append(parts, part)
			case map[string]any:
				if text, ok := part["text"].(string); ok && text != "" {
					parts = append(parts, text)
				}
			}
		}
		return strings.Join(parts, "\n\n")
	}
	return ""
}

// Fires post_api_request for a model request that was answered: the model that served it, the tokens it took and what they cost, and the
// advice of a mixture's advisers it was made with
func (a *Agent) postRequest(ctx context.Context, r *run, settings *config.Config, th *turning, route provider.Route, request *provider.Request,
	response *provider.Response, started time.Time, first *time.Time) {
	if !a.hooks.Has(settings, hooks.PostAPIRequest) {
		return
	}
	var cost *hooks.Cost
	if response.Usage != nil {
		priced := a.models.Host().Cost(ctx, settings, route, *response.Usage)
		cost = hooks.Priced(priced.USD, priced.Parts, priced.Status, priced.Source)
	}
	var references any
	r.mu.Lock()
	mix := r.mix
	r.mu.Unlock()
	if mix != nil && len(mix.advice) > 0 {
		listed := make([]any, 0, len(mix.advice))
		for _, each := range mix.advice {
			listed = append(listed, map[string]any{"label": each.label, "output": each.text, "failed": each.failed})
		}
		references = listed
	}
	ended := time.Now()
	var firstAt *float64
	if first != nil {
		at := epoch(*first)
		firstAt = &at
	}
	var window *int
	if n := a.window(ctx, settings, route); n > 0 {
		window = &n
	}
	message := response.Message
	assistant := hooks.Messages([]*sessionsv1.Message{message})[0]
	assistant["finish_reason"] = hooks.Optional(response.FinishReason)
	a.hooks.Fire(ctx, settings, hooks.APIResponse{Request: th.requestOf(route, request, started), Duration: ended.Sub(started).Seconds(),
		Finished: epoch(ended), FirstAt: firstAt, Finish: hooks.Optional(response.FinishReason), Messages: len(request.Messages),
		Answering: cmp.Or(response.Model, request.Model), Body: hooks.ResponseView(settings, request.Model, response), Usage: hooks.UsageOf(response.Usage),
		Window: window, Assistant: assistant, Chars: len([]rune(message.GetText())), ToolCalls: len(message.GetToolCalls()), References: references,
		Cost: cost})
}

// Fires api_request_error for one attempt of a model request that failed
func (a *Agent) requestFailed(ctx context.Context, settings *config.Config, th *turning, route provider.Route, request *provider.Request, err error,
	retries int, started time.Time) {
	if !a.hooks.Has(settings, hooks.APIRequestError) {
		return
	}
	ended := time.Now()
	kind := strings.TrimLeft(fmt.Sprintf("%T", err), "*")
	if i := strings.LastIndex(kind, "."); i >= 0 {
		kind = kind[i+1:]
	}
	event := hooks.APIError{Request: th.requestOf(route, request, started), Duration: ended.Sub(started).Seconds(), Finished: epoch(ended),
		Retries: retries, MaxRetries: settings.GetInt(agentconfig.APIMaxRetries), Reason: hooks.Optional(string(provider.ErrUnknown)),
		Error: hooks.Failure{Type: kind, Message: err.Error()}, Body: hooks.RequestView(settings, request)}
	if failure, ok := errors.AsType[*provider.APIError](err); ok {
		if failure.StatusCode != 0 {
			status := failure.StatusCode
			event.Status = &status
		}
		event.Retryable = failure.Retryable()
		event.Reason = hooks.Optional(cmp.Or(string(failure.Reason), string(failure.Kind)))
		event.Error.Type = "APIError"
		// A safety refusal the provider gave in a reply rather than an HTTP status is its own kind of error
		if failure.Reason == provider.ReasonContentPolicy && failure.StatusCode == 0 {
			event.Error.Type = "ContentPolicyBlocked"
		}
	}
	a.hooks.Fire(ctx, settings, event)
}

// What hands each failure of the request to the transform_api_error_classification hooks as the wire classifies it, their verdict in
// place of the wire's. nil when none is set
func (a *Agent) classifier(ctx context.Context, settings *config.Config, route provider.Route, request *provider.Request) func(*provider.APIError) {
	if !a.hooks.Has(settings, hooks.TransformAPIErrorClassification) {
		return nil
	}
	return func(failure *provider.APIError) {
		var status *int
		if failure.StatusCode != 0 {
			code := failure.StatusCode
			status = &code
		}
		body := failure.Body
		if body == nil {
			body = map[string]any{}
		}
		text := ""
		if failure.Err != nil {
			text = failure.Err.Error()
		}
		class := a.hooks.Classify(ctx, settings, hooks.Classify{Provider: failure.Provider, Model: failure.Model, Status: status, Type: failure.Type,
			Code: failure.Code, Message: failure.Message, Body: body, Error: text, Tokens: a.priced(settings, route).estimate(request.Messages),
			Window: a.window(ctx, settings, route), Count: len(request.Messages), DataUse: slices.Clone(request.DataUse)}, func(reason string) bool {
			_, known := provider.KnownReason(reason)
			return known
		})
		if class == nil {
			return
		}
		reason, _ := provider.KnownReason(class.Reason)
		failure.Reason, failure.Kind = reason, reason.Kind()
		// A hook's verdict replaces the wire's: each decision it leaves out takes the default of a fresh classification
		failure.Hints = provider.Hints{Retry: true}
		failure.Retry, failure.Compress, failure.Rotate, failure.Fallback = class.Retryable, class.Compress, class.Rotate, class.Fallback
		if class.Message != "" {
			failure.Message = class.Message
		}
		failure.Context = class.Context
		said := log.Info().Str("reason", class.Reason).Str("provider", failure.Provider)
		if status != nil {
			said = said.Int("status", *status)
		}
		said.Msg("A plugin hook classified the API error")
	}
}

// What the stream hooks are told of a reply the model wrote between its steps: the words the user is shown of it, empty for none, and
// whether the response streamed exactly them
type interimWords struct {
	text     string
	streamed bool
}

// heldInterim settles what a reply the model wrote between its steps shows before the store keeps it, a held turn none of its words, and
// gives what the stream hooks are told of it once the store kept it, read before the store lets go of what streamed of the response
func heldInterim(r *run, settings *config.Config, th *turning, reply *sessionsv1.Message) interimWords {
	if th.held {
		reply.Commentary = nil
		if strings.TrimSpace(transport.StripReasoning(reply.GetText())) != "" {
			reply.Display = "withheld"
		}
	}
	// The notes the model wrote between its steps while the profile shows them, each once, even when none of them shows anything;
	// otherwise its text. Its reasoning and the memory it recalled are left out of either
	var text string
	notes := reply.GetCommentary()
	if settings.GetBool(agentconfig.ShowCommentary) && slices.ContainsFunc(notes, func(note string) bool { return strings.TrimSpace(note) != "" }) {
		var said, seen []string
		for _, note := range notes {
			note = strings.TrimSpace(terminal.RedactReply(settings, memory.Unfenced(transport.StripReasoning(note))))
			if key := strings.Join(strings.Fields(note), " "); key != "" && !slices.Contains(seen, key) {
				said, seen = append(said, note), append(seen, key)
			}
		}
		text = strings.TrimSpace(strings.Join(said, "\n\n"))
	} else {
		text = strings.TrimSpace(memory.Unfenced(transport.StripReasoning(reply.GetText())))
	}
	if text == "" || text == "(empty)" {
		return interimWords{}
	}
	// The words count as streamed only when the response streamed exactly them, so a client that saw part of them is sent them whole
	r.mu.Lock()
	streamed := r.text.String()
	r.mu.Unlock()
	same := strings.Join(strings.Fields(text), " ") == strings.Join(strings.Fields(transport.StripReasoning(streamed)), " ")
	return interimWords{text: text, streamed: same}
}

// Tells the stream hooks the words of a reply the model wrote between its steps, once the store kept it
func (a *Agent) interim(ctx context.Context, settings *config.Config, th *turning, route provider.Route, words interimWords) {
	if words.text == "" {
		return
	}
	a.hooks.Stream(ctx, settings, hooks.Interim{Stream: th.stream(route, route.Model), Text: words.text, Streamed: words.streamed})
}

// Text the user is asked, as the human input hooks read it: the values the profile holds and its secrets masked whatever the profile
// says, and every hidden character shown, so a credential in a command never reaches a plugin. Empty when the masking fails, never the
// text as it was
func masked(cfg *config.Config, text string) (shown string) {
	defer func() {
		if p := recover(); p != nil {
			log.Error().Str("error", fmt.Sprint(p)).Msg("A question for the human input hooks could not be masked, so they get none")
			shown = ""
		}
	}()
	return tools.Visible(redact.Text(cfg.Profile(), text, redact.Mode{Force: true}))
}

// Settings the stored session runs with: its profile's with its own over them
func (a *Agent) stored(ctx context.Context, id string) (*sessionsv1.Session, *config.Config, error) {
	store, err := a.store()
	if err != nil {
		return nil, nil, err
	}
	session, err := store.Get(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	return session, a.config.In(session.GetProfile()).With(sessions.OverridesOf(session).Layer()), nil
}

// Runs the session's on_session_finalize hooks once, as it ends for good: what they have to tell the user. A session left for a new
// one names both
func (a *Agent) endSession(ctx context.Context, id, reason, replaced string) []string {
	a.mu.Lock()
	done := a.ended[id]
	a.ended[id] = true
	a.mu.Unlock()
	if done {
		return nil
	}
	return a.finalized(ctx, id, reason, replaced)
}

// Runs the on_session_finalize hooks of a session already marked ended
func (a *Agent) finalized(ctx context.Context, id, reason, replaced string) []string {
	ctx = context.WithoutCancel(ctx)
	session, settings, err := a.stored(ctx, id)
	if err != nil {
		return nil
	}
	event := hooks.Finalized{Session: id, Platform: platformOf(session), Reason: reason}
	if replaced != "" {
		event.Old, event.New = hooks.Optional(id), hooks.Optional(replaced)
	}
	return a.hooks.Finalize(ctx, settings, event)
}

// Ends the sessions as their hooks know it, such as those of an app that exits: what the hooks have to tell the user
func (a *Agent) Finalize(ctx context.Context, ids []string, reason string) []string {
	var out []string
	for _, id := range ids {
		out = append(out, a.endSession(ctx, id, cmp.Or(reason, "shutdown"), "")...)
	}
	return out
}

// Logs what the hooks of a session that ended with nobody watching had to tell the user
func unheard(id string, messages []string) {
	for _, message := range messages {
		log.Info().Str("session", id).Msg("Session end message: " + message)
	}
}

// A window that left its session for a new one: the session left ends as a new session, in this process when it runs it, its hooks told
// and what they say told in the new one, then on_session_reset
func (a *Agent) reset(ctx context.Context, left, id string) error {
	return a.leaveFor(ctx, left, id, sessions.EndNewSession, hooks.StopNewSession)
}

// Most pre_command hooks of one session that may wait their turn
const commandQueue = 32

// Slash commands that end or answer what the session's turn waits on, whose pre_command hooks run only while no turn does
var escapes = map[string]bool{"stop": true, "approve": true, "deny": true}

// pre_command hooks of one session waiting their turn, each run once those before it ran
type observing struct {
	pending int
	last    chan struct{}
}

// Queues the pre_command hooks of a slash command typed in the session, run after those queued before it: what is done once they ran,
// nil when nothing was queued, and what they made of the command, read once that is done
func (a *Agent) precommand(ctx context.Context, id, name, alias, args string) (<-chan struct{}, *hooks.Verdict) {
	verdict := &hooks.Verdict{}
	session, settings, err := a.stored(ctx, id)
	if err != nil || !a.hooks.Has(settings, hooks.PreCommand) {
		return nil, verdict
	}
	platform := platformOf(session)
	if escapes[name] {
		a.mu.Lock()
		r := a.runs[id]
		a.mu.Unlock()
		if r != nil {
			r.mu.Lock()
			busy := r.busy
			r.mu.Unlock()
			if busy {
				return nil, verdict
			}
		}
	}
	a.mu.Lock()
	q := a.commands[id]
	if q == nil {
		q = &observing{}
		a.commands[id] = q
	}
	if q.pending >= commandQueue {
		a.mu.Unlock()
		log.Warn().Msgf("pre_command for /%s dropped: %d deliveries already queued for this session", name, q.pending)
		return nil, verdict
	}
	q.pending++
	previous, done := q.last, make(chan struct{})
	q.last = done
	a.mu.Unlock()
	go func() {
		defer func() {
			a.mu.Lock()
			if q.pending--; q.pending == 0 && a.commands[id] == q {
				delete(a.commands, id)
			}
			a.mu.Unlock()
			close(done)
		}()
		if previous != nil {
			<-previous
		}
		// A command of a session of a chat app was typed there, and is named by the key of the chat that talks to the session
		surface, key := hooks.SurfaceApp, id
		if a.chats != nil {
			if _, chat := a.chats.Platform(settings, platform); chat {
				surface = hooks.SurfaceChats
				if host := a.chats.Host(); host != nil {
					if talking, ok := host.KeyOf(settings.Profile(), id); ok {
						key = talking
					}
				}
			}
		}
		*verdict = a.hooks.PreCommand(context.WithoutCancel(ctx), settings, hooks.Command{Surface: surface, Name: name, Alias: alias, Args: args,
			SessionKey: &key, Platform: &platform})
	}()
	return done, verdict
}
