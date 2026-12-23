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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/memory"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentfailure "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/export"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/internal/trajectories"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// withheldPrompt replaces user message text when blocked by a pre_llm_call hook.
const withheldPrompt = "[Message held back: one of your pre_llm_call hooks blocked it.]"

// blockedExit is the exit reason when a pre_llm_call hook blocks a message, causing the memory plugin to skip the turn.
const blockedExit = "blocked_by_plugin_pre_llm_call"

// pendingToolReply closes a turn that ended on a pending tool result when explain_endings is disabled.
const pendingToolReply = "No reply: the turn stopped while a tool result was still pending. Send “continue” to let the model sum up."

// keepWithheld moves the original text to Withheld and replaces the model-visible text with withheldPrompt.
func (a *Agent) keepWithheld(message *sessionsv1.Message) *sessionsv1.Message {
	message.Withheld, message.Text, message.Sent, message.Media = message.GetText(), withheldPrompt, "", nil
	return message
}

// turning holds per-turn state for hooks on the turn context.
type turning struct {
	hooks.Turn
	// Raw user message passed to hooks.
	message string
	// Number of model calls in this turn and the latest request ID.
	calls   int
	request string
	// Whether replies are buffered until transform_llm_output hooks run.
	held bool
	// Self-imposed turn exit reason (e.g., step limit), or empty on normal reply, error, or stop.
	exit string
	// Final user-visible reply for this turn, or empty.
	final string
	// Model's finish reason from its last reply.
	finish string
	// Latest model and provider used by this turn.
	model, provider string
	// Whether a model request is currently in flight.
	calling bool
	// Stored user message row ID, or 0 if not yet stored.
	row int64
	// Whether the turn responds to a session notice rather than a user message.
	notice bool
	// Author of the triggering message, if any.
	author tools.Author
	// Restart counter since the last model response (restarts.go).
	restarts restarts
	// Whether the answer reuses already-streamed text (empty.go).
	reused bool
	// Attempted and rejected tool call counts (tally.go).
	tally tally
	// Session source read by turn review.
	source string
	// Tool names offered to the model in this turn.
	offered []string
	// Data-use limits of content sent to the model so far.
	uses []string
}

type turningKey struct{}

// turningOf returns the turn hook state from ctx, or nil outside a turn.
func turningOf(ctx context.Context) *turning {
	th, _ := ctx.Value(turningKey{}).(*turning)
	return th
}

// beginTurn initializes turn hook state and attaches its IDs and output-hold flag to ctx.
func (a *Agent) beginTurn(ctx context.Context, r *run, settings *config.Config, session *sessionsv1.Session, surface, message string) (context.Context, *turning) {
	task := uuid.NewString()
	id := fmt.Sprintf("%s:%s:%s", cmp.Or(r.sessionID(), "session"), task, strs.Random(4))
	th := &turning{Turn: hooks.Turn{Session: r.sessionID(), Task: task, ID: id, Platform: surface, Cwd: session.GetDirectory(),
		Fork: forkContext(ctx), Run: runIdentity(ctx)}, message: message, held: a.hooks.Holds(settings)}
	return th.bind(ctx), th
}

// bind returns a context carrying the current turn and request state.
func (th *turning) bind(ctx context.Context) context.Context {
	turn := th.Turn
	turn.Request, turn.DataUse = th.request, slices.Clone(th.uses)
	return context.WithValue(hooks.WithTurn(ctx, turn), turningKey{}, th)
}

// preLLM runs pre_llm_call hooks on the user message and history, returning any block reason, extra context, and notices.
func (a *Agent) preLLM(ctx context.Context, r *run, settings *config.Config, th *turning, history []*sessionsv1.Message, model,
	told string, uses []string) (block, extra string, notices []string) {
	if !a.hooks.Has(settings, hooks.PreLLMCall) {
		return "", "", nil
	}
	shown := sent(history)
	sent := hooks.Messages(shown)
	// Preserve display and category annotations on non-transcript rows so hooks can inspect the last user message.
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
	// Attribute sender to the triggering message's author, not the previous chat participant.
	return a.hooks.PreLLMCall(ctx, settings, hooks.Prompt{Session: th.Session, Task: th.Task, Turn: th.ID, Message: th.message,
		History: sent, First: len(history) == 0, Model: model, Platform: th.Platform, Parent: parent, Sender: hooks.Optional(th.author.ID),
		SenderName: th.author.Name, SenderBot: th.author.Bot, DataUse: dataUse(uses, contexts.DataUse(shown))})
}

// Hears sets the chat gateway registry used to resolve session chat targets.
func (a *Agent) Hears(chats *gateway.Registry) {
	a.chats = chats
}

// transform strips recalled-memory fences and runs transform_llm_output hooks on message, preserving the original in Sent.
// Returns the pre-hook text (empty when held) and whether hooks modified it.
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

// transformHeld runs transform_llm_output hooks on an intermediate held-turn reply while preserving th.final.
func (a *Agent) transformHeld(ctx context.Context, settings *config.Config, th *turning, message *sessionsv1.Message) {
	final := th.final
	a.transform(ctx, settings, message)
	th.final = final
}

// answer transforms, annotates, and appends the turn's final reply, recording hook changes on the turn claim.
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

// endTurn flushes usage, closes any dangling tool-result tail, and fires post_llm_call, on_session_end, and trajectory hooks.
func (a *Agent) endTurn(ctx context.Context, r *run, settings *config.Config, th *turning, err error) {
	interrupted := ctx.Err() != nil
	ctx = context.WithoutCancel(ctx)
	// Flush usage deltas before end hooks run so session counters are current, proceeding if the drain times out.
	if store, serr := a.store(); serr == nil {
		store.FlushUsage(ctx, sessions.UsageFlushWait)
	}
	failed := err != nil && !interrupted
	cause := fault.CauseUnknown
	if failed && errors.Is(err, fault.ErrPersistence) {
		cause = fault.CauseOf(err)
	}
	a.closeTail(ctx, r, settings, th, interrupted, failed)
	// Set empty halt reasons during server shutdown to StopShutdown.
	r.mu.Lock()
	halt := r.halt
	r.mu.Unlock()
	if halt == "" && a.ctx.Err() != nil {
		halt = hooks.StopShutdown
	}
	// Prefer explicit turn exit reasons (e.g., exceeded restarts) over generic failure messages.
	reason := th.exit
	switch {
	case interrupted && th.calling:
		reason = interruptedReason(halt)
	case interrupted:
		reason = haltReason(halt)
	case failed && reason == "":
		// Mask secrets in error text embedded in the exit reason.
		reason = maskedFailure(r.profileName(), failedExit(err, th.calls))
	case reason == "":
		reason = fmt.Sprintf("text_response(finish_reason=%s)", cmp.Or(th.finish, "stop"))
	}
	// If the exit reason represents a failure, mark the turn as failed.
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
	// Save turn metadata for stop hooks (stopped.go).
	if interrupted {
		r.severed = th.Turn
	}
	// Record turn state and persistence error cause on the turn claim.
	if c := r.claimed; c != nil {
		c.kept.turn, c.kept.cause = th, cause
	}
	// Keep the tool call counts and the store fault for the runner request that waits on this turn (drive.go).
	r.tallied = turnTally{}
	r.tallied.attempted, r.tallied.refused, r.tallied.names = th.tally.counts()
	if cause != fault.CauseUnknown {
		r.tallied.stored = string(cause)
	}
	r.mu.Unlock()
	// Evaluate memory review cadence before end hooks inspect it. A hosted profile never starts a background review of this machine,
	// and a single query starts none either: nobody comes back to it once its answer is out (finite.go).
	var review *hooks.ReviewSignals
	if _, hosted := terminal.Hosted(settings); !hosted && !r.finite.Load() && a.memory != nil && a.memory.Host() != nil {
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
	// Turns ending at the step limit are not considered completed.
	completed := th.final != "" && !failed && !interrupted && th.exit != agentfailure.ExitBudget && !strings.HasPrefix(reason, agentfailure.ExitSteps) &&
		!strings.HasPrefix(reason, agentfailure.ExitTruncated) && !strings.HasPrefix(reason, agentfailure.ExitCallDropped)
	a.hooks.Fire(ctx, settings, hooks.TurnEnded{Session: th.Session, Task: th.Task, Turn: th.ID, Completed: completed, Failed: failed,
		Interrupted: interrupted, Reason: reason, Model: th.model, Platform: th.Platform})
	a.keepTrajectory(ctx, r, settings, th.model, completed)
}

// closeTail appends a closing assistant message if the turn ended on a tool result so user messages never follow tool results directly.
func (a *Agent) closeTail(ctx context.Context, r *run, settings *config.Config, th *turning, interrupted, failed bool) {
	store, err := a.store()
	if err != nil {
		return
	}
	messages, err := store.Messages(ctx, r.sessionID(), sessions.Model)
	if err != nil {
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Failed to read session transcript tail")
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
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Failed to close turn ending on a tool result")
	}
}

// keepTrajectory exports and saves the turn trajectory when trajectory saving is enabled. A hosted profile writes none, because
// nothing of a hosted session is kept on this machine's disk.
func (a *Agent) keepTrajectory(ctx context.Context, r *run, settings *config.Config, model string, completed bool) {
	if a.trajectories == nil || !trajectories.Saving(settings) {
		return
	}
	if _, hosted := terminal.Hosted(settings); hosted {
		return
	}
	id := r.sessionID()
	store, err := a.store()
	if err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Failed to save session trajectory")
		return
	}
	transcripts, err := store.Export(ctx, &sessionsv1.ExportRequest{Filter: &sessionsv1.Filter{Profile: settings.Profile(), Ids: []string{id},
		IncludeHidden: true}})
	if err != nil || len(transcripts) == 0 {
		log.Warn().Str("session", id).Err(err).Msg("Failed to save session trajectory")
		return
	}
	transcript := transcripts[0]
	if err := a.trajectories.Turn(settings, transcript, export.Tools(a.tools, settings, transcript), cmp.Or(model, transcript.GetSession().GetModel()),
		completed); err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Failed to save session trajectory")
	}
}

// failedExit maps a turn failure error to its on_session_end exit reason.
func failedExit(err error, calls int) string {
	if errors.Is(err, fault.ErrPersistence) {
		return agentfailure.ExitPersistence
	}
	// Mark exhausted context errors as compression-spent so callers can rotate to a new session.
	if errors.Is(err, contexts.ErrExhausted) {
		return agentfailure.ExitCompressionSpent
	}
	if _, ok := errors.AsType[*provider.APIError](err); ok {
		return agentfailure.ExitRetries
	}
	return agentfailure.ExitLocal + "(" + fmt.Sprintf("Error during local message processing after API call #%d: %s", calls, err) + ")"
}

// requestOf builds the hook Request metadata for a model call.
func (th *turning) requestOf(route provider.Route, request *provider.Request, started time.Time) hooks.Request {
	return hooks.Request{Task: th.Task, Turn: th.ID, ID: th.request, Session: th.Session, Platform: th.Platform, Model: request.Model,
		Provider: route.Provider, BaseURL: route.Shown(), Mode: string(route.Mode), Count: th.calls, Started: epoch(started),
		DataUse: slices.Clone(request.DataUse)}
}

// stream builds the hook Stream metadata for a streaming reply.
func (th *turning) stream(route provider.Route, model string) hooks.Stream {
	return hooks.Stream{Turn: th.ID, Iteration: th.calls, Session: th.Session, Model: model, Provider: route.Provider, Surface: cmp.Or(th.Platform, "cli"),
		DataUse: th.dataUse()}
}

// dataUse returns a clone of the turn's data-use limits, or nil outside a turn.
func (th *turning) dataUse() []string {
	if th == nil {
		return nil
	}
	return slices.Clone(th.uses)
}

// epoch converts a time to seconds since the Unix epoch.
func epoch(t time.Time) float64 {
	return float64(t.UnixNano()) / 1e9
}

// preRequest fires pre_api_request and optionally dumps the request payload. For HTTP exchanges, it defers firing until Request.Sending
// runs after middleware, returning a fallback callback if the request is short-circuited before sending.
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
	// Fire once on first send (ignoring transport retries) or on completion if never sent.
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

// sentEvent enriches an APIRequest hook event with the sanitized wire body, messages, and system prompt.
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

// wireMessages extracts message objects from a wire JSON array, or nil if invalid.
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

// wireSystem extracts the system prompt from body fields (system, instructions) or developer/system messages.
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

// wireText extracts plain text from a string or content block slice.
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

// postRequest fires post_api_request with response metadata, token cost, and mixture adviser references.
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

// requestFailed fires api_request_error for a failed model request attempt.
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
		// Treat provider safety refusals without an HTTP status as ContentPolicyBlocked.
		if failure.Reason == provider.ReasonContentPolicy && failure.StatusCode == 0 {
			event.Error.Type = "ContentPolicyBlocked"
		}
	}
	a.hooks.Fire(ctx, settings, event)
}

// classifier returns a hook callback that overrides provider API error classifications, or nil if no hook is configured.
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
		// When replacing the provider classification, reset omitted fields to defaults.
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
		said.Msg("Plugin hook classified API error")
	}
}

// interimWords holds user-visible text for an interim reply and whether it matched the streamed output exactly.
type interimWords struct {
	text     string
	streamed bool
}

// heldInterim prepares an interim assistant reply for persistence and returns the text and stream-match flag for stream hooks.
func heldInterim(r *run, settings *config.Config, th *turning, reply *sessionsv1.Message) interimWords {
	if th.held {
		reply.Commentary = nil
		if strings.TrimSpace(transport.StripReasoning(reply.GetText())) != "" {
			reply.Display = "withheld"
		}
	}
	// Show deduplicated commentary when configured, or the reply text otherwise, stripping reasoning and memory fences.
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
	// Mark as streamed only if the full text matches what was already streamed.
	r.mu.Lock()
	streamed := r.text.String()
	r.mu.Unlock()
	same := strings.Join(strings.Fields(text), " ") == strings.Join(strings.Fields(transport.StripReasoning(streamed)), " ")
	return interimWords{text: text, streamed: same}
}

// interim fires stream interim hooks for a persisted assistant reply.
func (a *Agent) interim(ctx context.Context, settings *config.Config, th *turning, route provider.Route, words interimWords) {
	if words.text == "" {
		return
	}
	a.hooks.Stream(ctx, settings, hooks.Interim{Stream: th.stream(route, route.Model), Text: words.text, Streamed: words.streamed})
}

// masked redacts profile secrets and normalizes hidden characters for human-input hooks, returning empty if redaction panics.
func masked(cfg *config.Config, text string) (shown string) {
	defer func() {
		if p := recover(); p != nil {
			log.Error().Str("error", fmt.Sprint(p)).Msg("Failed to mask human-input hook prompt, omitting text")
			shown = ""
		}
	}()
	return tools.Visible(redact.Text(cfg.Profile(), text, redact.Mode{Force: true}))
}

// stored loads a session and its layered configuration (profile plus session overrides).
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

// endSession runs on_session_finalize hooks once per session, optionally recording its replacement ID.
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

// finalized runs on_session_finalize hooks for an already-marked ended session, then settles the worktrees the session owns by the
// server's rule, or hands one to the session that replaced it when that one works in it, and returns the messages of both.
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
	messages := a.hooks.Finalize(ctx, settings, event)
	if a.worktrees != nil {
		messages = append(messages, a.worktrees.Ended(ctx, settings, id, reason, replaced)...)
	}
	return messages
}

// Finalize runs on_session_finalize hooks for the given session IDs and returns their messages in the order of ids.
func (a *Agent) Finalize(ctx context.Context, ids []string, reason string) []string {
	said := a.endAll(ctx, ids, reason)
	var out []string
	for _, id := range ids {
		out = append(out, said[id]...)
	}
	return out
}

// endAll ends sessions for good, firing each one's on_session_finalize hooks once and all of them together, so one slow hook does
// not spend the time of the sessions after it. It returns the messages the hooks gave per session. A session ended here is skipped
// by the agent's own shutdown sweep.
func (a *Agent) endAll(ctx context.Context, ids []string, reason string) map[string][]string {
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		out = map[string][]string{}
	)
	for _, id := range slices.Compact(slices.Sorted(slices.Values(ids))) {
		wg.Go(func() {
			defer spared("ending a session")
			said := a.endSession(ctx, id, cmp.Or(reason, "shutdown"), "")
			if len(said) == 0 {
				return
			}
			mu.Lock()
			out[id] = said
			mu.Unlock()
		})
	}
	wg.Wait()
	return out
}

// unheard logs session-end hook messages that have no active watcher.
func unheard(id string, messages []string) {
	for _, message := range messages {
		log.Info().Str("session", id).Msg("Session end message: " + message)
	}
}

// reset closes left and starts a new session, firing end and reset hooks.
func (a *Agent) reset(ctx context.Context, left, id string) error {
	return a.leaveFor(ctx, left, id, sessions.EndNewSession, hooks.StopNewSession)
}

// commandQueue limits queued pre_command hook executions per session.
const commandQueue = 32

// escapes are slash commands that interrupt or answer a waiting turn and bypass pre_command queuing while busy.
var escapes = []string{"stop", "approve", "deny"}

// observing tracks serialized pre_command hook deliveries for a session.
type observing struct {
	pending int
	last    chan struct{}
}

// precommand queues serialized pre_command hooks for a slash command and returns a completion channel and verdict. from is the
// platform the command came from, or "" for one that names none, which the hooks are told came from the surface the session is on.
func (a *Agent) precommand(ctx context.Context, id, from, name, alias, args string) (<-chan struct{}, *hooks.Verdict) {
	verdict := &hooks.Verdict{}
	session, settings, err := a.stored(ctx, id)
	if err != nil || !a.hooks.Has(settings, hooks.PreCommand) {
		return nil, verdict
	}
	platform := cmp.Or(from, platformOf(session))
	if slices.Contains(escapes, name) {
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
		// A panic in a pre_command hook lets the command run as if the hook allowed it, and the queue behind it moves on.
		defer spared("running the pre_command hooks")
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
		// Commands on chat platforms originate from the gateway surface and use the chat conversation key.
		surface, key := hooks.SurfaceClient, id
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
