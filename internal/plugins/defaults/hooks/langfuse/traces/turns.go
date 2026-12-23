package traces

import (
	"cmp"
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// forgotten is how long an idle turn stays open before forced eviction.
const forgotten = 6 * time.Hour

// unanswered is recorded when a turn ends with an in-flight call or tool.
const unanswered = "The turn ended before this call's response was recorded."

// turn tracks an active turn trace and its open model and tool observations.
type turn struct {
	trace   *trace
	root    *observation
	profile string
	session string
	// Active model call generations keyed by request ID.
	calls map[string]*observation
	// Active tool observations keyed by call ID or queued by tool name.
	tools  map[string]*observation
	queued map[string][]*observation
	// Completed and in-flight tool calls attached to the root output.
	made []map[string]any
	// Final assistant response text from PostLLMCall.
	reply   string
	updated time.Time
}

// subagent tracks an active delegated subagent span.
type subagent struct {
	obs     *observation
	started time.Time
}

// beginning provides fields needed to open or update a turn trace.
type beginning struct {
	session, task, turn, request, platform, provider, model, mode string
	// User message and optional sender ID.
	message, user string
}

// turnKey selects the map key identifying a turn.
func turnKey(turn, task, request string) string {
	return cmp.Or(turn, task, request)
}

// epoch converts hook Unix seconds to time.Time, returning zero for non-positive values.
func epoch(seconds float64) time.Time {
	if seconds <= 0 {
		return time.Time{}
	}
	return time.Unix(0, int64(seconds*1e9))
}

// begin returns or opens a turn trace, nesting under a subagent span when applicable. Caller must hold t.mu.
func (t *Traces) begin(ctx context.Context, cfg *config.Config, target Target, b beginning) *turn {
	key := turnKey(b.turn, b.task, b.request)
	now := time.Now()
	if open := t.turns[key]; open != nil {
		open.updated = now
		if open.trace.user == "" && b.user != "" && open.root.root {
			open.trace.user = b.user
		}
		return open
	}
	t.evict()
	profile := cfg.Profile()
	var input any
	if b.message != "" {
		input = map[string]any{"role": "user", "content": content{b.message}}
	}
	metadata := map[string]any{"source": "icebath", "task_id": b.task, "turn_id": b.turn, "api_request_id": b.request, "platform": b.platform,
		"provider": b.provider, "model": b.model, "api_mode": b.mode, "capture_mode": target.Capture, "profile": profile}
	open := &turn{profile: profile, session: b.session, calls: map[string]*observation{}, tools: map[string]*observation{},
		queued: map[string][]*observation{}, updated: now}
	if sub := t.subagents[b.session]; sub != nil {
		// Nest subagent turns under the delegating subagent observation.
		metadata["child_session_id"] = b.session
		open.root = sub.obs.child("Subagent turn", "chain", input, metadata)
		open.trace = sub.obs.trace
		t.turns[key] = open
		t.moved(profile)
		return open
	}
	tags, attributes := t.tagged(ctx, profile, b.session, b.platform)
	for name, value := range attributes {
		metadata[name] = value
	}
	seed := cmp.Or(b.session, "sessionless") + "::" + cmp.Or(b.turn, b.request, b.task, key)
	tr := &trace{id: traceID(seed), name: turnName, session: cmp.Or(b.session, key), user: b.user, tags: tags,
		metadata: map[string]string{"profile": profile}, input: input}
	for name, value := range attributes {
		tr.metadata[name] = value
	}
	tr.sampled = sampled(tr.id, target.Sample)
	open.trace = tr
	open.root = &observation{profile: profile, trace: tr, id: spanID(), parent: spanID(), name: turnName, kind: "chain", start: now, root: true,
		input: input, metadata: metadata}
	t.turns[key] = open
	t.moved(profile)
	say(target, profile, "started trace for turn "+key)
	return open
}

// tagged builds trace tags and metadata for platform, run source, and board task.
func (t *Traces) tagged(ctx context.Context, profile, session, platform string) ([]string, map[string]string) {
	tags := []string{"icebath", "langfuse"}
	attributes := map[string]string{}
	if surface := strings.ToLower(strings.TrimSpace(platform)); surface != "" {
		tags = append(tags, "platform:"+surface)
	}
	trigger := "interactive"
	if t.runs != nil && session != "" {
		for _, record := range t.runs.Load().Runs {
			if record.Session != session || record.Profile != profile {
				continue
			}
			trigger = record.Source
			attributes["run_id"], attributes["run_source"] = record.ID, record.Source
			if record.Origin != "" {
				attributes["run_origin"] = record.Origin
				tags = append(tags, record.Source+":"+record.Origin)
			}
			break
		}
	}
	tags = append(tags, "trigger:"+trigger)
	if task := hooks.BoardTaskOf(ctx); task != "" {
		attributes["board_task"] = task
	}
	return tags, attributes
}

// evict closes the stalest open entries when active turn, subagent, or helper counts exceed limits. Caller must hold t.mu.
func (t *Traces) evict() {
	for len(t.turns) >= openTurns {
		stalest, at := "", time.Time{}
		for key, open := range t.turns {
			if stalest == "" || open.updated.Before(at) {
				stalest, at = key, open.updated
			}
		}
		t.finish(stalest, "WARNING", "Evicted: too many concurrent open turns.")
	}
	for len(t.subagents) >= openOthers {
		oldest, at := "", time.Time{}
		for key, sub := range t.subagents {
			if oldest == "" || sub.started.Before(at) {
				oldest, at = key, sub.started
			}
		}
		sub := t.subagents[oldest]
		delete(t.subagents, oldest)
		sub.obs.level, sub.obs.status = "WARNING", "Evicted: too many concurrent open subagents."
		t.close(sub.obs)
	}
	for len(t.helpers) >= openOthers {
		oldest, at := "", time.Time{}
		for key, o := range t.helpers {
			if oldest == "" || o.start.Before(at) {
				oldest, at = key, o.start
			}
		}
		o := t.helpers[oldest]
		delete(t.helpers, oldest)
		o.level, o.status = "WARNING", "Evicted: too many concurrent open helper calls."
		t.close(o)
	}
}

// finish closes a turn trace, marks unfinished child spans as errors, and attaches final output. Caller must hold t.mu.
func (t *Traces) finish(key, level, status string) {
	open := t.turns[key]
	if open == nil {
		return
	}
	delete(t.turns, key)
	for _, o := range open.calls {
		o.level, o.status = "ERROR", unanswered
		t.close(o)
	}
	for _, o := range open.tools {
		o.level, o.status = "ERROR", unanswered
		t.close(o)
	}
	for _, queue := range open.queued {
		for _, o := range queue {
			o.level, o.status = "ERROR", unanswered
			t.close(o)
		}
	}
	var output any
	if open.reply != "" || len(open.made) > 0 {
		out := map[string]any{"content": content{open.reply}}
		if len(open.made) > 0 {
			calls := make([]any, len(open.made))
			for i, call := range open.made {
				calls[i] = call
			}
			out["tool_calls"] = calls
		}
		output = out
	}
	root := open.root
	root.output = output
	if root.root {
		open.trace.output = output
	}
	if level != "" {
		root.level, root.status = level, status
	}
	t.close(root)
}

// sweep closes turns that have had no activity past the forgotten timeout. Caller must hold t.mu.
func (t *Traces) sweep() {
	for key, open := range t.turns {
		if time.Since(open.updated) > forgotten {
			t.finish(key, "WARNING", "Timed out: no turn activity for "+strs.Span(forgotten)+".")
		}
	}
}

// ending closes all open turns, subagents, and helper calls on shutdown.
func (t *Traces) ending() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for key := range t.turns {
		t.finish(key, "WARNING", "icebath shut down before the turn completed.")
	}
	for key, sub := range t.subagents {
		delete(t.subagents, key)
		sub.obs.level, sub.obs.status = "WARNING", "icebath shut down before the subagent completed."
		t.close(sub.obs)
	}
	for key, o := range t.helpers {
		delete(t.helpers, key)
		o.level, o.status = "WARNING", "icebath shut down before the call completed."
		t.close(o)
	}
}

// Prompted opens a turn trace on user prompt and records sender attribution when enabled.
func (t *Traces) Prompted(ctx context.Context, cfg *config.Config, target Target, p hooks.Prompt) {
	user := ""
	if target.EndUser && p.Sender != nil {
		user = strings.TrimSpace(*p.Sender)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.begin(ctx, cfg, target, beginning{session: p.Session, task: p.Task, turn: p.Turn, platform: p.Platform, model: p.Model, message: p.Message,
		user: user})
}

// Requested starts a generation span for a model API call.
func (t *Traces) Requested(ctx context.Context, cfg *config.Config, target Target, r hooks.APIRequest) {
	t.mu.Lock()
	defer t.mu.Unlock()
	open := t.begin(ctx, cfg, target, beginning{session: r.Session, task: r.Task, turn: r.Turn, request: r.ID, platform: r.Platform,
		provider: r.Provider, model: r.Model, mode: r.Mode, message: r.Message})
	key := cmp.Or(r.ID, strconv.Itoa(r.Count))
	if previous := open.calls[key]; previous != nil {
		delete(open.calls, key)
		previous.level, previous.status = "WARNING", "Retried before previous attempt finished."
		t.close(previous)
	}
	input := conversation(r.Sent, r.Messages, r.System)
	metadata := map[string]any{"provider": r.Provider, "platform": r.Platform, "api_mode": r.Mode, "base_url": r.BaseURL,
		"message_count": r.MessageCount, "approx_input_tokens": r.Tokens, "tool_count": r.ToolCount, "retry_count": r.Retries}
	if chars := systemChars(input); chars > 0 {
		metadata["system_prompt_chars"] = chars
	}
	if len(r.DataUse) > 0 {
		metadata["data_use"] = r.DataUse
	}
	generation := open.root.child("Model call "+strconv.Itoa(max(r.Count, 1)), "generation", input, metadata)
	generation.model, generation.parameters = r.Model, parameters(r.Parameters, r.Mode, r.Provider)
	if started := epoch(r.Started); !started.IsZero() {
		generation.start = started
	}
	open.calls[key] = generation
	open.updated = time.Now()
}

// Answered closes a model generation span with its response, usage, and cost.
func (t *Traces) Answered(ctx context.Context, cfg *config.Config, target Target, r hooks.APIResponse) {
	t.mu.Lock()
	defer t.mu.Unlock()
	open := t.turns[turnKey(r.Turn, r.Task, r.ID)]
	if open == nil {
		return
	}
	key := cmp.Or(r.ID, strconv.Itoa(r.Count))
	generation := open.calls[key]
	delete(open.calls, key)
	open.updated = time.Now()
	if generation == nil {
		return
	}
	calls := toolCalls(r.Assistant)
	for _, call := range calls {
		open.made = append(open.made, clone(call))
	}
	generation.output = reply(r.Assistant, calls)
	generation.usage, generation.cost = usageOf(r.Usage), costOf(r.Usage, r.Cost)
	generation.metadata["tool_call_count"] = max(r.ToolCalls, len(calls))
	if r.Duration > 0 {
		generation.metadata["api_duration_s"] = float64(time.Duration(r.Duration*1e9).Round(time.Millisecond)) / 1e9
	}
	if r.Finish != nil && *r.Finish != "" {
		generation.metadata["finish_reason"] = *r.Finish
	}
	if r.Window != nil {
		generation.metadata["context_length"] = *r.Window
	}
	if r.Answering != "" && r.Answering != generation.model {
		generation.metadata["requested_model"] = generation.model
		generation.model = r.Answering
	}
	if r.FirstAt != nil {
		generation.first = epoch(*r.FirstAt)
	}
	generation.end = epoch(r.Finished)
	t.close(generation)
}

// Failed closes a failed model generation span with error status and retry metadata.
func (t *Traces) Failed(ctx context.Context, cfg *config.Config, target Target, r hooks.APIError) {
	t.mu.Lock()
	defer t.mu.Unlock()
	open := t.turns[turnKey(r.Turn, r.Task, r.ID)]
	if open == nil {
		return
	}
	key := cmp.Or(r.ID, strconv.Itoa(r.Count))
	generation := open.calls[key]
	delete(open.calls, key)
	open.updated = time.Now()
	if generation == nil {
		return
	}
	generation.level, generation.status = "ERROR", strs.Head(cmp.Or(r.Error.Type, "api_request_error"), 200)
	generation.metadata["error"] = true
	generation.metadata["error_type"] = r.Error.Type
	generation.metadata["error_message"] = content{r.Error.Message}
	generation.metadata["retry_count"], generation.metadata["max_retries"], generation.metadata["retryable"] = r.Retries, r.MaxRetries, r.Retryable
	if r.Status != nil {
		generation.metadata["status_code"] = *r.Status
	}
	if r.Reason != nil {
		generation.metadata["reason"] = *r.Reason
	}
	if r.Duration > 0 {
		generation.metadata["api_duration_s"] = float64(time.Duration(r.Duration*1e9).Round(time.Millisecond)) / 1e9
	}
	generation.end = epoch(r.Finished)
	t.close(generation)
}

// ToolStarted opens a tool observation under the active turn.
func (t *Traces) ToolStarted(ctx context.Context, cfg *config.Config, target Target, c hooks.ToolCall) {
	t.mu.Lock()
	defer t.mu.Unlock()
	open := t.turns[turnKey(c.Turn, c.Task, c.Request)]
	if open == nil {
		return
	}
	o := open.root.child("Tool: "+c.Tool, "tool", content{c.Args}, map[string]any{"tool_name": c.Tool, "tool_call_id": c.ID})
	if c.ID != "" {
		open.tools[c.ID] = o
	} else {
		open.queued[c.Tool] = append(open.queued[c.Tool], o)
	}
	open.updated = time.Now()
}

// ToolDone closes a tool observation with result, duration, and status level.
func (t *Traces) ToolDone(ctx context.Context, cfg *config.Config, target Target, d hooks.ToolDone) {
	t.mu.Lock()
	defer t.mu.Unlock()
	open := t.turns[turnKey(d.Turn, d.Task, d.Request)]
	if open == nil {
		return
	}
	open.updated = time.Now()
	var o *observation
	if d.ID != "" {
		o = open.tools[d.ID]
		delete(open.tools, d.ID)
	}
	if queue := open.queued[d.Tool]; o == nil && len(queue) > 0 {
		o = queue[0]
		if len(queue) == 1 {
			delete(open.queued, d.Tool)
		} else {
			open.queued[d.Tool] = queue[1:]
		}
	}
	if o == nil {
		o = open.root.child("Tool: "+d.Tool, "tool", content{d.Args}, map[string]any{"tool_name": d.Tool, "tool_call_id": d.ID})
		o.start = time.Now().Add(-time.Duration(d.Duration) * time.Millisecond)
	}
	result := toolOutput{name: d.Tool, args: d.Args, result: d.Result}
	o.output = result
	o.metadata["args"] = content{d.Args}
	o.metadata["duration_ms"], o.metadata["status"] = d.Duration, d.Status
	if len(d.DataUse) > 0 {
		o.metadata["data_use"] = d.DataUse
	}
	switch d.Status {
	case "error":
		o.level = "ERROR"
	case "blocked", "cancelled":
		o.level = "WARNING"
	}
	if o.level != "" {
		o.status = strs.Head(cmp.Or(strs.Deref(d.ErrorType), d.Status), 200)
	}
	if d.ErrorMessage != nil {
		o.metadata["error_message"] = content{*d.ErrorMessage}
	}
	if d.ID != "" {
		for i := len(open.made) - 1; i >= 0; i-- {
			if open.made[i]["id"] != d.ID {
				continue
			}
			open.made[i]["output"] = result
			if function, ok := open.made[i]["function"].(map[string]any); ok {
				function["output"] = result
			}
			break
		}
	}
	t.close(o)
}

// Replied records the final assistant response for the turn.
func (t *Traces) Replied(ctx context.Context, cfg *config.Config, target Target, a hooks.Answered) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if open := t.turns[turnKey(a.Turn, a.Task, "")]; open != nil {
		open.reply, open.updated = a.Response, time.Now()
	}
}

// Ended closes the turn trace with completion, warning, or error status.
func (t *Traces) Ended(ctx context.Context, cfg *config.Config, target Target, e hooks.TurnEnded) {
	t.mu.Lock()
	defer t.mu.Unlock()
	key := turnKey(e.Turn, e.Task, "")
	open := t.turns[key]
	if open == nil {
		return
	}
	open.root.metadata["turn_exit_reason"] = e.Reason
	open.root.metadata["completed"], open.root.metadata["failed"], open.root.metadata["interrupted"] = e.Completed, e.Failed, e.Interrupted
	level := ""
	switch {
	case e.Failed:
		level = "ERROR"
	case e.Interrupted, !e.Completed:
		level = "WARNING"
	}
	t.finish(key, level, strs.Head(e.Reason, 200))
	say(target, open.profile, "ended trace for turn "+key)
	t.nudge()
}

// Finalized closes any remaining turns for a finalized session and nudges export on shutdown.
func (t *Traces) Finalized(ctx context.Context, cfg *config.Config, target Target, f hooks.Finalized) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for key, open := range t.turns {
		if open.session == f.Session && f.Session != "" {
			t.finish(key, "", "")
		}
	}
	if f.Reason == "shutdown" {
		t.nudge()
	}
}

// SubagentStarted opens a subagent observation under the parent turn or as its own trace.
func (t *Traces) SubagentStarted(ctx context.Context, cfg *config.Config, target Target, s hooks.SubagentStarted) {
	child := strs.Deref(s.ChildSession)
	if child == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.evict()
	metadata := map[string]any{"child_session_id": child, "child_subagent_id": s.ChildAgent, "child_role": s.Role}
	if parent := strs.Deref(s.ParentAgent); parent != "" {
		metadata["parent_subagent_id"] = parent
	}
	name := "Subagent: " + cmp.Or(s.Role, "delegate")
	var o *observation
	if open := t.turns[s.ParentTurn]; open != nil {
		under := open.root
		if call := hooks.CallOf(ctx); call != "" && open.tools[call] != nil {
			under = open.tools[call]
		}
		o = under.child(name, "agent", content{s.Goal}, metadata)
		open.updated = time.Now()
	} else {
		profile := cfg.Profile()
		tr := &trace{id: traceID(child + "::subagent"), name: name, session: cmp.Or(strs.Deref(s.Parent), child),
			tags: []string{"icebath", "langfuse", "trigger:subagent"}, metadata: map[string]string{"profile": profile}, input: content{s.Goal}}
		tr.sampled = sampled(tr.id, target.Sample)
		o = &observation{profile: profile, trace: tr, id: spanID(), parent: spanID(), name: name, kind: "agent", start: time.Now(), root: true,
			input: content{s.Goal}, metadata: metadata}
	}
	t.subagents[child] = &subagent{obs: o, started: time.Now()}
	t.moved(o.profile)
}

// SubagentStopped closes a subagent observation and any remaining child turns.
func (t *Traces) SubagentStopped(ctx context.Context, cfg *config.Config, target Target, s hooks.SubagentStopped) {
	child := strs.Deref(s.ChildSession)
	if child == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	sub := t.subagents[child]
	if sub == nil {
		return
	}
	for key, open := range t.turns {
		if open.session == child {
			t.finish(key, "", "")
		}
	}
	delete(t.subagents, child)
	o := sub.obs
	if s.Summary != nil {
		o.output = content{*s.Summary}
		if o.root {
			o.trace.output = o.output
		}
	}
	o.metadata["child_role"], o.metadata["status"], o.metadata["duration_ms"] = strs.Deref(s.Role), s.Status, s.Duration
	o.metadata["tool_call_count"], o.metadata["tool_calls"] = len(s.Steps), content{s.Steps}
	status := strings.ToLower(s.Status)
	switch {
	case strings.Contains(status, "fail"), strings.Contains(status, "error"), strings.Contains(status, "timeout"):
		o.level, o.status = "ERROR", strs.Head(s.Status, 200)
	case strings.Contains(status, "interrupt"), strings.Contains(status, "cancel"), strings.Contains(status, "stop"):
		o.level, o.status = "WARNING", strs.Head(s.Status, 200)
	}
	t.close(o)
}

// HelperAsked starts a generation span for an auxiliary model call.
func (t *Traces) HelperAsked(ctx context.Context, cfg *config.Config, target Target, r hooks.AuxRequest) {
	key := r.ID + ":" + strconv.Itoa(r.Retries)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.evict()
	input := conversation(nil, r.Sent, r.System)
	metadata := map[string]any{"aux_task": r.Job, "provider": r.Provider, "api_mode": r.Mode, "base_url": r.BaseURL, "retry_count": r.Retries,
		"message_count": r.Messages, "approx_input_tokens": r.Tokens, "streaming": r.Streamed}
	if len(r.DataUse) > 0 {
		metadata["data_use"] = r.DataUse
	}
	name := "Helper: " + strings.ReplaceAll(r.Job, "_", " ")
	var o *observation
	if open := t.turns[turnKey(r.Turn, r.Task, "")]; open != nil && r.Turn != "" {
		o = open.root.child(name, "generation", input, metadata)
		open.updated = time.Now()
	} else {
		profile := cfg.Profile()
		tr := &trace{id: traceID(key + "::helper"), name: name, session: r.Session, tags: []string{"icebath", "langfuse", "helper:" + r.Job},
			metadata: map[string]string{"profile": profile}, input: input}
		tr.sampled = sampled(tr.id, target.Sample)
		o = &observation{profile: profile, trace: tr, id: spanID(), parent: spanID(), name: name, kind: "generation", start: time.Now(),
			root: true, input: input, metadata: metadata}
	}
	o.model = r.Model
	limits := map[string]any{}
	if r.MaxTokens != nil {
		limits["max_tokens"] = *r.MaxTokens
	}
	o.parameters = parameters(limits, r.Mode, r.Provider)
	if started := epoch(r.Started); !started.IsZero() {
		o.start = started
	}
	t.helpers[key] = o
	t.moved(o.profile)
}

// HelperAnswered closes an auxiliary model generation span.
func (t *Traces) HelperAnswered(ctx context.Context, cfg *config.Config, target Target, r hooks.AuxResponse) {
	key := r.ID + ":" + strconv.Itoa(r.Retries)
	t.mu.Lock()
	defer t.mu.Unlock()
	o := t.helpers[key]
	if o == nil {
		return
	}
	delete(t.helpers, key)
	if r.Error != nil {
		o.level, o.status = "ERROR", strs.Head(cmp.Or(strs.Deref(r.ErrorType), "helper_call_error"), 200)
		o.metadata["error_message"] = content{*r.Error}
	} else {
		assistant, _ := assistantOf(r.Body)
		calls := toolCalls(assistant)
		o.output = reply(assistant, calls)
		o.usage, o.cost = usageOf(r.Usage), costOf(r.Usage, r.Cost)
		if r.Finish != nil && *r.Finish != "" {
			o.metadata["finish_reason"] = *r.Finish
		}
		if served := strs.Deref(r.Answering); served != "" && served != o.model {
			o.metadata["requested_model"] = o.model
			o.model = served
		}
	}
	if r.Duration > 0 {
		o.metadata["api_duration_s"] = float64(time.Duration(r.Duration*1e9).Round(time.Millisecond)) / 1e9
	}
	if o.root {
		o.trace.output = o.output
	}
	o.end = epoch(r.Finished)
	t.close(o)
}
