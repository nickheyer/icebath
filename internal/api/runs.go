package api

import (
	"bytes"
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	apiconfig "github.com/lotekrelay/icebath/v2/internal/api/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Run lifecycle status values reported by the runs API.
const (
	runQueued    = "queued"
	runRunning   = "running"
	runWaiting   = "waiting_for_approval"
	runStopping  = "stopping"
	runCompleted = "completed"
	runFailed    = "failed"
	runCancelled = "cancelled"
)

// Retention bounds for in-memory run events and completed run records, how long a run is followed once the server shuts down, and
// the lock-release check interval while watching a live run owned by another process.
const (
	eventLimit = 5000
	runKept    = time.Hour
	runLimit   = 500
	leftWait   = time.Minute
	remotePoll = 250 * time.Millisecond
)

// approvalWords normalizes client approval responses to canonical choices.
var approvalWords = sync.OnceValue(func() map[string]string {
	return map[string]string{"once": "once", "approve": "once", "approved": "once", "allow": "once", "yes": "once", "y": "once",
		"session": "session", "always": "always", "deny": "deny", "denied": "deny", "reject": "deny", "rejected": "deny", "no": "deny", "n": "deny"}
})

// tracked stores live state and buffered events for an asynchronous API run.
type tracked struct {
	// API that tracks the run, for tool labels on its events.
	api                *API
	id, profile, model string
	// Hashed profile and API key of the caller that started the run, the only caller that may read or control it.
	owner   string
	created time.Time
	turn    *turn
	// Here marks a run executing in this process, which takes approvals, answers and steering through this server.
	here bool
	// Bot delivery that carries the run when the Bot Session took its message, the bots plugin that owns it, and the cancel that stops
	// waiting on it.
	delivery string
	bots     BotChats
	cancel   context.CancelFunc

	mu      sync.Mutex
	session string
	status  string
	updated time.Time
	// Pending approval and clarification prompts.
	approvals []runner.Approval
	questions *runner.Questions
	// Sequential event buffer and subscriber wakeup channels.
	events  []map[string]any
	first   int
	last    string
	waiting map[chan struct{}]struct{}
	// Final outcome populated once the run completes.
	ended  bool
	output string
	used   *usage
	reply  runner.Reply
}

// event appends a run event and wakes any active SSE listeners, skipping events that arrive after the run ended.
func (t *tracked) event(name string, fields map[string]any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ended {
		return
	}
	t.appendEvent(name, fields)
}

// appendEvent appends a run event and wakes active SSE listeners. The caller holds t.mu.
func (t *tracked) appendEvent(name string, fields map[string]any) {
	t.last, t.updated = name, time.Now()
	event := map[string]any{"event": name, "run_id": t.id, "timestamp": float64(time.Now().UnixMilli()) / 1000}
	for key, value := range fields {
		event[key] = value
	}
	t.events = append(t.events, event)
	if over := len(t.events) - eventLimit; over > 0 {
		t.events, t.first = t.events[over:], t.first+over
	}
	for wake := range t.waiting {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

// note updates run state from a runner step and emits corresponding run events.
func (t *tracked) note(step runner.Step, limit int) {
	t.mu.Lock()
	if t.status == runQueued {
		t.status = runRunning
		t.mu.Unlock()
		t.event("run.started", nil)
		t.mu.Lock()
	}
	switch {
	case step.Prompted:
		t.approvals = step.Approvals
		if t.status == runRunning && len(step.Approvals) > 0 {
			t.status = runWaiting
		} else if t.status == runWaiting && len(step.Approvals) == 0 {
			t.status = runRunning
		}
	case step.Asked:
		t.questions = step.Questions
	case step.Continued != "":
		t.session = step.Continued
	}
	t.mu.Unlock()
	switch {
	case step.Restart:
		t.event("message.restart", nil)
	case step.Delta != "":
		t.event("message.delta", map[string]any{"delta": step.Delta})
	case step.Reasoning != "":
		t.event("reasoning.delta", map[string]any{"delta": step.Reasoning})
	case step.Prompted && len(step.Approvals) > 0:
		t.event("approval.request", approvalsOf(t.id, step.Approvals))
	case step.Asked && step.Questions != nil:
		asked := make([]any, 0, len(step.Questions.Questions))
		for _, question := range step.Questions.Questions {
			asked = append(asked, map[string]any{"id": question.ID, "text": question.Text, "choices": question.Choices, "multi": question.Multi,
				"secret": question.Secret})
		}
		request := map[string]any{"request_id": step.Questions.ID, "questions": asked}
		if step.Questions.From != "" {
			request["from"] = step.Questions.From
		}
		t.event("clarify.request", request)
	case step.Progress != nil:
		progress := map[string]any{"tool": step.Progress.Tool, "tool_call_id": step.Progress.Call, "message": step.Progress.Message,
			"progress": step.Progress.Done}
		if step.Progress.Total != nil {
			progress["total"] = *step.Progress.Total
		}
		t.event("tool.progress", progress)
	case step.Continued != "":
		t.event("run.continued", map[string]any{"session_id": step.Continued})
	case step.Notice != "":
		t.event("run.notice", map[string]any{"message": step.Notice})
	case step.Message != nil && step.Message.GetRole() == sessionsv1.Role_ROLE_ASSISTANT:
		if thought := strings.TrimSpace(step.Message.GetReasoning()); thought != "" {
			t.event("reasoning.available", map[string]any{"text": thought})
		}
		if text := strings.TrimSpace(step.Message.GetText()); text != "" && len(step.Message.GetToolCalls()) > 0 {
			t.event("message.interim", map[string]any{"text": text, "already_streamed": true})
		}
		for _, call := range step.Message.GetToolCalls() {
			// Unwrap tool_search proxy calls so events report the underlying tool.
			call = tools.Shown(call)
			arguments := cmp.Or(call.GetShown(), call.GetArguments())
			started := map[string]any{"tool": call.GetName(), "tool_call_id": call.GetId(), "arguments": arguments}
			if t.api != nil {
				started["title"], started["label"], started["emoji"] = t.api.shown(call.GetName(), arguments)
			}
			t.event("tool.started", started)
		}
	case step.Message != nil && step.Message.GetRole() == sessionsv1.Role_ROLE_TOOL:
		// Secrets are masked before the cut, so a cut never leaves part of a secret in the stream.
		t.event("tool.completed", map[string]any{"tool": step.Message.GetToolName(), "tool_call_id": step.Message.GetToolCallId(),
			"failed": step.Message.GetFailed(), "result": clipped(redact.Text(t.profile, step.Message.GetText(), redact.Mode{Force: true}), limit)})
	}
}

// statusOf maps a finished run's reply to the status the run ends with.
func statusOf(reply runner.Reply) string {
	switch reason, completed := finished(reply); {
	case reason == "cancelled":
		return runCancelled
	case !completed:
		return runFailed
	}
	return runCompleted
}

// end records the final run status, output, and token usage.
func (t *tracked) end(reply runner.Reply, output string, used *usage) {
	status := statusOf(reply)
	reply.Failure = scrubbed(t.profile, reply.Failure)
	t.mu.Lock()
	if t.ended {
		t.mu.Unlock()
		return
	}
	t.ended, t.status, t.reply, t.output, t.used = true, status, reply, output, used
	t.approvals, t.questions = nil, nil
	if reply.Session != "" {
		t.session = reply.Session
	}
	t.appendEvent("run."+status, t.outcomeLocked())
	t.mu.Unlock()
}

// outcome builds the summary fields of a finished run.
func (t *tracked) outcome() map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.outcomeLocked()
}

// outcomeLocked builds the summary fields of a finished run. The caller holds t.mu.
func (t *tracked) outcomeLocked() map[string]any {
	out := map[string]any{"completed": t.status == runCompleted, "partial": t.status != runCompleted && strings.TrimSpace(t.output) != "",
		"interrupted": t.status == runCancelled, "output": t.output, "session_id": t.session}
	// What the run used as the agent counted it across every session the run continued into, which the runner's records keep, else the
	// token totals read from the session when the agent counted none.
	switch {
	case t.reply.Used != (runner.Usage{}):
		out["usage"] = usageBlock(t.reply.Used)
	case t.used != nil:
		out["usage"] = map[string]any{"input_tokens": t.used.Input, "output_tokens": t.used.Output, "total_tokens": t.used.Input + t.used.Output}
	}
	if len(t.reply.Helpers) > 0 {
		helpers := make(map[string]any, len(t.reply.Helpers))
		for task, used := range t.reply.Helpers {
			helpers[task] = usageBlock(used)
		}
		out["helpers"], out["helpers_total"] = helpers, usageBlock(t.reply.HelpersTotal)
	}
	if t.reply.Tier != "" {
		out["service_tier"] = t.reply.Tier
	}
	if t.reply.Failure != "" {
		out["error"] = t.reply.Failure
	}
	if t.status != runCompleted && t.reply.Reason != "" {
		out["turn_exit_reason"] = t.reply.Reason
	}
	if t.delivery != "" {
		out["delivery_id"] = t.delivery
	}
	return out
}

// told returns the run status as a JSON map.
func (t *tracked) told() map[string]any {
	t.mu.Lock()
	out := map[string]any{"object": "icebath.run", "run_id": t.id, "status": t.status, "created_at": t.created.Unix(),
		"updated_at": t.updated.Unix(), "session_id": t.session, "model": t.model, "last_event": t.last}
	if len(t.approvals) > 0 {
		out["approvals"] = approvalsOf(t.id, t.approvals)["approvals"]
	}
	if t.delivery != "" {
		out["delivery_id"] = t.delivery
	}
	ended := t.ended
	t.mu.Unlock()
	if ended {
		for key, value := range t.outcome() {
			out[key] = value
		}
	}
	return out
}

// track registers a new run owned by owner, records the owner so status reads after the run ends stay scoped, and prunes old completed
// entries. Every run records its events, so /v1/runs/{id}/events follows a session chat, a chat completion or a response the same way it
// follows a /v1/runs run.
func (a *API) track(cfg *config.Config, t *turn, model, session, owner string) *tracked {
	run := &tracked{api: a, id: "run_" + t.run.ID, profile: cfg.Profile(), model: model, owner: owner, created: time.Now(), updated: time.Now(),
		turn: t, here: true, session: session, status: runQueued, waiting: map[chan struct{}]struct{}{}}
	a.mu.Lock()
	a.live[run.id] = run
	a.mu.Unlock()
	a.prune()
	a.own(cfg, run.id, owned{Scope: owner, Model: model})
	run.event("run.queued", nil)
	return run
}

// own records the caller that owns run id, and for a Bot Session run the delivery that carries it.
func (a *API) own(cfg *config.Config, id string, record owned) {
	record.At = time.Now()
	if err := a.keep(cfg, func(state *kept) { state.Owners[id] = record }); err != nil {
		log.Warn().Err(err).Str("run", id).Msg("Failed to record the owner of an API run")
	}
}

// Ended keeps the status a /v1/runs run ended with in its owner record, in whichever process ends the run (runner.Follower). A replayed
// keyed start then reports how the run ended after live tracking and the runner's records dropped it.
func (a *API) Ended(record runner.Record) {
	if record.Source != Source || record.Origin != runsOrigin || record.Profile == "" {
		return
	}
	cfg, err := a.config.Of(record.Profile)
	if err != nil {
		return
	}
	id, status := "run_"+record.ID, statusOf(record.Reply)
	if _, known := a.kept(cfg).Owners[id]; !known {
		return
	}
	if err := a.keep(cfg, func(state *kept) {
		if found, ok := state.Owners[id]; ok {
			found.Status = status
			state.Owners[id] = found
		}
	}); err != nil {
		log.Warn().Err(err).Str("run", id).Msg("Failed to record how an API run ended")
	}
}

// Delivered completes runner.Follower. An API run answers the caller that follows it and is never delivered through the runner.
func (a *API) Delivered(string, runner.Sending) {}

// retrack follows a /v1/runs run that reruns in this process after a restart, so its status, event stream and controls report the rerun
// to its end. The run is tracked from its first step or its end, so a rerun that never opens is reported from the runner's records.
func (a *API) retrack(cfg *config.Config, cut runner.Cut, taking *runner.Taking) {
	id := "run_" + cut.Record.ID
	created := cut.Record.Started
	if created.IsZero() {
		created = time.Now()
	}
	keptOwner := a.kept(cfg).Owners[id]
	run := &tracked{api: a, id: id, profile: cfg.Profile(), model: strs.Filled(keptOwner.Model, modelName(cfg)), owner: keptOwner.Scope,
		created: created, updated: time.Now(), here: true, session: cut.Request.Session, status: runQueued, waiting: map[chan struct{}]struct{}{}}
	var once sync.Once
	follow := func() {
		once.Do(func() {
			a.mu.Lock()
			a.live[id] = run
			a.mu.Unlock()
			a.prune()
			run.event("run.queued", map[string]any{"session_id": run.session, "rerun": true})
		})
	}
	limit := cfg.GetInt(apiconfig.ToolOutputLimit)
	taking.Request.Watch = func(step runner.Step) {
		follow()
		run.note(step, limit)
	}
	taking.Ended = func(ran *runner.Run) {
		follow()
		run.end(ran.Reply, a.inlined(cfg, ran.Reply.Text), nil)
	}
}

// runState uses the tracked status, the runner's records, or the status the owner record kept when the run ended (API.Ended), and
// defaults to queued until one of them is available.
func (a *API) runState(cfg *config.Config, id string) string {
	a.mu.Lock()
	run := a.live[id]
	a.mu.Unlock()
	if run != nil {
		if !run.here && run.delivery == "" {
			a.refreshRemote(cfg, run)
		}
		run.mu.Lock()
		defer run.mu.Unlock()
		return run.status
	}
	found, known := a.kept(cfg).Owners[id]
	if known && found.Delivery != "" {
		if bot, err := a.botAgain(a.runner.Context(), cfg, id, found); err == nil {
			bot.mu.Lock()
			defer bot.mu.Unlock()
			return bot.status
		}
	}
	for _, record := range a.runner.Live(cfg.Profile()) {
		if "run_"+record.ID == id && record.Source == Source {
			if record.State == runner.Waiting {
				return runQueued
			}
			return runRunning
		}
	}
	for _, record := range a.runner.Recent(cfg.Profile()) {
		if "run_"+record.ID == id && record.Source == Source {
			return statusOf(record.Reply)
		}
	}
	if known && found.Status != "" {
		return found.Status
	}
	return runQueued
}

// prune evicts completed runs beyond runLimit, oldest first, and completed runs older than runKept.
func (a *API) prune() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.live) > runLimit {
		type aged struct {
			id string
			at time.Time
		}
		var old []aged
		for _, known := range a.live {
			known.mu.Lock()
			if known.ended {
				old = append(old, aged{known.id, known.updated})
			}
			known.mu.Unlock()
		}
		slices.SortFunc(old, func(x, y aged) int { return x.at.Compare(y.at) })
		for _, known := range old[:min(len(old), len(a.live)-runLimit)] {
			delete(a.live, known.id)
		}
	}
	for id, known := range a.live {
		known.mu.Lock()
		stale := known.ended && time.Since(known.updated) > runKept
		known.mu.Unlock()
		if stale {
			delete(a.live, id)
		}
	}
}

// sameOwner compares a recorded run owner with the asking caller's owner scope in constant time. An unrecorded owner matches nobody.
func sameOwner(recorded, asking string) bool {
	return recorded != "" && subtle.ConstantTimeCompare([]byte(recorded), []byte(asking)) == 1
}

// run looks up the run named by the run_id path value among active tracked runs, live runner records and recent history. A run another
// caller started, or one whose owner is unknown, is reported as not found.
func (a *API) run(r *http.Request, cfg *config.Config) (*tracked, error) {
	id, scope := r.PathValue("run_id"), ownerScope(cfg, r.Context())
	a.mu.Lock()
	run := a.live[id]
	a.mu.Unlock()
	if run != nil && run.profile == cfg.Profile() {
		if !sameOwner(run.owner, scope) {
			return nil, missing("run_not_found", "Run %s was not found.", id)
		}
		if !run.here && run.delivery == "" {
			a.refreshRemote(cfg, run)
		}
		return run, nil
	}
	found, ok := a.kept(cfg).Owners[id]
	if !ok || !sameOwner(found.Scope, scope) {
		return nil, missing("run_not_found", "Run %s was not found.", id)
	}
	if found.Delivery != "" {
		return a.botAgain(r.Context(), cfg, id, found)
	}
	// Marks abandoned runs left by exited processes as cancelled so they appear in Recent, and follows active remote runs to completion.
	for _, record := range a.runner.Live(cfg.Profile()) {
		if "run_"+record.ID != id || record.Source != Source {
			continue
		}
		if record.State == runner.Left && a.runner.Settle(cfg.Profile(), record.ID, cutOff) {
			break
		}
		return a.remoteFollow(cfg, id, scope, found.Model, record), nil
	}
	for _, record := range a.runner.Recent(cfg.Profile()) {
		if "run_"+record.ID == id && record.Source == Source {
			kept := &tracked{api: a, id: id, profile: cfg.Profile(), model: strs.Filled(found.Model, modelName(cfg)), owner: scope,
				created: record.Started, updated: record.Ended, session: record.Session, waiting: map[chan struct{}]struct{}{}}
			kept.end(record.Reply, a.inlined(cfg, record.Reply.Text), nil)
			if !record.Ended.IsZero() {
				kept.mu.Lock()
				kept.updated = record.Ended
				kept.mu.Unlock()
			}
			return kept, nil
		}
	}
	return nil, missing("run_not_found", "Run %s was not found.", id)
}

// remoteFollow registers and watches an active run executing in another icebath process until it completes or loses its lock.
func (a *API) remoteFollow(cfg *config.Config, id, owner, model string, record runner.Record) *tracked {
	status, initial := runRunning, "run.started"
	if record.State == runner.Waiting {
		status, initial = runQueued, "run.queued"
	}
	run := &tracked{api: a, id: id, profile: cfg.Profile(), model: strs.Filled(model, modelName(cfg)), owner: owner, created: record.Started,
		updated: time.Now(), session: record.Session, status: status, waiting: map[chan struct{}]struct{}{}}
	fields := map[string]any{}
	if record.Session != "" {
		fields["session_id"] = record.Session
	}
	run.event(initial, fields)
	a.mu.Lock()
	if known := a.live[id]; known != nil {
		a.mu.Unlock()
		if !known.here && known.delivery == "" {
			a.refreshRemote(cfg, known)
		}
		return known
	}
	a.live[id] = run
	a.mu.Unlock()
	a.prune()
	ctx := a.runner.Context()
	runsDir := filepath.Join(a.config.ProfileDir(cfg.Profile()), "runs")
	watch := fsx.NewWatch(filepath.Join(runsDir, record.ID+".json"), filepath.Join(runsDir, "live", record.ID+".json"))
	go func() {
		defer watch.Close()
		tick := time.NewTicker(remotePoll)
		defer tick.Stop()
		for {
			if a.refreshRemote(cfg, run) {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-watch.Changed():
			case <-tick.C:
			}
		}
	}()
	return run
}

// refreshRemote updates a tracked remote run from the runner's live and completed records, returning true once the run ends.
func (a *API) refreshRemote(cfg *config.Config, run *tracked) bool {
	run.mu.Lock()
	if run.ended {
		run.mu.Unlock()
		return true
	}
	run.mu.Unlock()
	rawID := strings.TrimPrefix(run.id, "run_")
	live := func() (runner.Record, bool) {
		for _, record := range a.runner.Live(cfg.Profile()) {
			if record.ID == rawID && record.Source == Source {
				return record, true
			}
		}
		return runner.Record{}, false
	}
	if record, ok := live(); ok {
		if record.State != runner.Left || !a.runner.Settle(cfg.Profile(), record.ID, cutOff) {
			run.mu.Lock()
			if !run.ended {
				if run.status == runQueued && record.State != runner.Waiting {
					run.status = runRunning
					fields := map[string]any{}
					if started := cmp.Or(record.Session, run.session); started != "" {
						fields["session_id"] = started
					}
					run.appendEvent("run.started", fields)
				}
				if record.Session != "" && record.Session != run.session {
					was := run.session
					run.session = record.Session
					if was != "" {
						run.appendEvent("run.continued", map[string]any{"session_id": record.Session})
					}
				}
			}
			ended := run.ended
			run.mu.Unlock()
			return ended
		}
	}
	for _, record := range a.runner.Recent(cfg.Profile()) {
		if record.ID == rawID && record.Source == Source {
			run.end(record.Reply, a.inlined(cfg, record.Reply.Text), nil)
			return true
		}
	}
	if _, ok := live(); ok {
		return false
	}
	run.mu.Lock()
	session := run.session
	run.mu.Unlock()
	run.end(runner.Reply{Session: session, Stopped: true, Failure: cutOff}, "", nil)
	return true
}

// runs returns routes for submitting, inspecting, streaming, and controlling async runs.
func (a *API) runs() []Route {
	return []Route{
		{Name: "runs", Method: http.MethodPost, Path: "/v1/runs", Handle: a.startRun},
		{Name: "run_status", Method: http.MethodGet, Path: "/v1/runs/{run_id}", Handle: a.runStatus},
		{Name: "run_events", Method: http.MethodGet, Path: "/v1/runs/{run_id}/events", Handle: a.runEvents},
		{Name: "run_approval", Method: http.MethodPost, Path: "/v1/runs/{run_id}/approval", Handle: a.runApproval},
		{Name: "run_clarify", Method: http.MethodPost, Path: "/v1/runs/{run_id}/clarify", Handle: a.runClarify},
		{Name: "run_steer", Method: http.MethodPost, Path: "/v1/runs/{run_id}/steer", Handle: a.runSteer},
		{Name: "run_stop", Method: http.MethodPost, Path: "/v1/runs/{run_id}/stop", Handle: a.runStop},
		{Name: "run_unknown_resolution", Method: http.MethodPost, Path: "/v1/runs/{run_id}/resolve-unknown", Handle: a.runResolve},
	}
}

// runRequest is the JSON request body for POST /v1/runs.
type runRequest struct {
	Model        string          `json:"model"`
	Provider     string          `json:"provider"`
	Input        json.RawMessage `json:"input"`
	Instructions string          `json:"instructions"`
	Session      string          `json:"session_id"`
	Previous     string          `json:"previous_response_id"`
	History      json.RawMessage `json:"conversation_history"`
	Author       json.RawMessage `json:"author"`
	// Folder a new session works in, which continue_latest and a session_ref of "latest" also search. Empty is the profile's working
	// folder.
	Directory string `json:"directory"`
	// Session overrides the message carries, applied as AgentService.Send applies them.
	Overrides *runOverrides `json:"overrides"`
	// Skips approval prompts for the rest of the session, as AgentService.Send's yolo does.
	Yolo bool `json:"yolo"`
	// Reasoning effort of the run, as reasoning_effort.
	Effort string `json:"effort"`
	// Session to send to by reference: an ID, the start of one, a title, or "latest" for the newest session in directory.
	SessionRef string `json:"session_ref"`
	// Sends to the newest session whose folder lies in directory.
	ContinueLatest bool `json:"continue_latest"`
	// Sends to the session with this title, and with create_if_missing makes one with that title when none has it.
	ContinueTitle   string `json:"continue_title"`
	CreateIfMissing bool   `json:"create_if_missing"`
}

// runOverrides is the overrides object of a /v1/runs request, the session overrides of AgentService's Overrides.
type runOverrides struct {
	Skills           []string `json:"skills"`
	MaxTurns         *int     `json:"max_turns"`
	RunBudget        *float64 `json:"run_budget"`
	PassSessionID    *bool    `json:"pass_session_id"`
	IgnoreRules      *bool    `json:"ignore_rules"`
	IgnoreUserConfig *bool    `json:"ignore_user_config"`
	SafeMode         *bool    `json:"safe_mode"`
	Checkpoints      *bool    `json:"checkpoints"`
}

// launch returns the overrides as a runner job carries them.
func (o *runOverrides) launch() runner.Launch {
	if o == nil {
		return runner.Launch{}
	}
	return runner.Launch{Skills: o.Skills, MaxTurns: o.MaxTurns, RunBudget: o.RunBudget, PassSessionID: o.PassSessionID,
		IgnoreRules: o.IgnoreRules, IgnoreUserConfig: o.IgnoreUserConfig, SafeMode: o.SafeMode, Checkpoints: o.Checkpoints}
}

// chooses reports whether the request names its session by session_ref, continue_latest or continue_title.
func (body runRequest) chooses() bool {
	return strings.TrimSpace(body.SessionRef) != "" || body.ContinueLatest || strings.TrimSpace(body.ContinueTitle) != ""
}

// existing reports whether the request sends to a session that already exists and works in its own folder: one given by session_id,
// previous_response_id or a session_ref other than latest, or by continue_title without create_if_missing.
func (body runRequest) existing() bool {
	ref := strings.TrimSpace(body.SessionRef)
	return strings.TrimSpace(body.Session) != "" || strings.TrimSpace(body.Previous) != "" ||
		ref != "" && !strings.EqualFold(ref, "latest") || strings.TrimSpace(body.ContinueTitle) != "" && !body.CreateIfMissing
}

// choice refuses a request that gives more than one of session_id, previous_response_id, session_ref, continue_latest, continue_title and
// a session key, asks to make a session without naming its title, gives a title the store cannot keep, or gives a folder the session
// key's own conversation decides. scope is the request's session key.
func (body runRequest) choice(scope string) error {
	ways := 0
	for _, given := range []bool{strings.TrimSpace(body.Session) != "", strings.TrimSpace(body.Previous) != "",
		strings.TrimSpace(body.SessionRef) != "", body.ContinueLatest, strings.TrimSpace(body.ContinueTitle) != "", scope != ""} {
		if given {
			ways++
		}
	}
	switch {
	case ways > 1:
		return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_session_choice",
			Message: "Name the session one way: session_id, previous_response_id, session_ref, continue_latest, continue_title or a " +
				"session key. Keep one of them."}
	case body.CreateIfMissing && strings.TrimSpace(body.ContinueTitle) == "":
		return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_session_choice", Param: "create_if_missing",
			Message: "create_if_missing makes a session with the title continue_title names. Set continue_title, or leave " +
				"create_if_missing out."}
	case strings.TrimSpace(body.Directory) != "" && scope != "":
		return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_directory", Param: "directory",
			Message: "A session key keeps its conversation in the session it opened, so it takes no directory. Leave directory out, or " +
				"send without the session key."}
	}
	// A title is looked up and made in its stored form (sessions.SanitizeTitle), so a run finds the session it made by the title it gave,
	// and a title the store cannot keep is refused before anything is made.
	if title := strings.TrimSpace(body.ContinueTitle); title != "" {
		switch clean, err := sessions.SanitizeTitle(title); {
		case err != nil:
			return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_title", Param: "continue_title",
				Message: strs.Full(err.Error())}
		case clean == "":
			return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_title", Param: "continue_title",
				Message: "continue_title has no visible text. Give the session a title with visible text."}
		}
	}
	return nil
}

// folder returns the folder a run names, checked as SessionService.Create checks the folder of a new session, or the profile's working
// folder when the run names none.
func (a *API) folder(cfg *config.Config, dir string) (string, error) {
	if dir = strings.TrimSpace(dir); dir == "" {
		return a.sessions.Folder(cfg)
	}
	if filepath.IsAbs(dir) {
		return dir, nil
	}
	if a.terminal != nil {
		if backend, err := a.terminal.Configured(cfg); err == nil && backend.Remote {
			if dir == "~" || strings.HasPrefix(dir, "~/") || strings.HasPrefix(dir, "/") {
				return dir, nil
			}
			return "", &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_directory", Param: "directory",
				Message: "A folder on the remote machine is written as an absolute path or starts with ~, such as ~/code/site."}
		}
	}
	return "", &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_directory", Param: "directory",
		Message: "The directory must be an absolute path, such as /home/you/project."}
}

// openIn creates an API session as open does, in folder dir.
func (a *API) openIn(ctx context.Context, cfg *config.Config, store sessions.Store, dir, who, title string, history []said,
	bound bool) (string, error) {
	made := &sessionsv1.Session{Profile: cfg.Profile(), Source: Source, Directory: dir}
	// Store the caller key as Peer.UserId for per-user session queries.
	if who != "" {
		made.Peer = &sessionsv1.Peer{UserId: who}
		if !bound {
			made.Peer.SessionKey = who
		}
	}
	messages := make([]*sessionsv1.Message, 0, len(history))
	for _, one := range history {
		messages = append(messages, &sessionsv1.Message{Role: one.role, Text: one.text})
	}
	session, err := store.Create(ctx, made, messages...)
	if err != nil {
		return "", err
	}
	if title = strings.TrimSpace(title); title != "" {
		if next, err := store.NextTitle(ctx, cfg.Profile(), title); err == nil {
			store.SetTitle(ctx, session.GetId(), next, sessions.TitleDerived)
		}
	}
	return session.GetId(), nil
}

// chosen returns the session a run names by reference, as the newest session of its folder, or by title, which it makes in folder dir
// with that title when none has it and the request asks for one.
func (a *API) chosen(ctx context.Context, cfg *config.Config, store sessions.Store, body runRequest, dir string) (string, error) {
	ref := strings.TrimSpace(body.SessionRef)
	// choice refused a title the store cannot keep, so title is already in its stored form.
	title, _ := sessions.SanitizeTitle(strings.TrimSpace(body.ContinueTitle))
	switch {
	case body.ContinueLatest || strings.EqualFold(ref, "latest"):
		found, err := a.latest(ctx, cfg, store, dir)
		if err != nil {
			return "", err
		}
		return found.GetId(), nil
	case ref != "":
		found, err := a.resolve(ctx, cfg, store, ref)
		if err != nil {
			return "", err
		}
		return found.GetId(), nil
	}
	found, err := store.Titled(ctx, cfg.Profile(), title)
	switch {
	case errors.Is(err, sessions.ErrNotFound) && body.CreateIfMissing:
	case errors.Is(err, sessions.ErrNotFound):
		return "", missing("session_not_found", "No session has the title %s. Set create_if_missing to start a session with that title.", title)
	case err != nil:
		return "", err
	case found.GetProfile() != cfg.Profile():
		return "", missing("session_not_found", "No session has the title %s. Set create_if_missing to start a session with that title.", title)
	default:
		return found.GetId(), nil
	}
	// The bots plugin makes the Bot Session, the same way it does for POST /api/sessions, so a run never makes an ordinary session under
	// the Bot Session title, which the bots plugin would then treat as the Bot Session.
	if chats, ok := a.botChats(); ok && title == sessions.BotChat {
		fields := []string{"title"}
		if strings.TrimSpace(body.Directory) != "" {
			fields = []string{"directory", "title"}
		}
		chat, refused, err := chats.BotChat(ctx, cfg, fields)
		switch {
		case err != nil:
			return "", err
		case len(refused) > 0:
			return "", botFieldsRefused(refused)
		}
		return chat.GetId(), nil
	}
	// The title is the person's, so a title the agent derives later never takes its place and the next run finds the session by it.
	session, err := a.openIn(ctx, cfg, store, dir, "", "", nil, false)
	if err != nil {
		return "", err
	}
	if _, err := store.SetTitle(ctx, session, title, sessions.TitleUser); err != nil {
		dropped := a.drop(ctx, store, session)
		// A request that made a session with this title first holds the title, and this run goes to that session instead of a second.
		if _, lost := errors.AsType[*sessions.TitleConflict](err); lost && dropped == nil {
			if held, again := store.Titled(ctx, cfg.Profile(), title); again == nil && held.GetProfile() == cfg.Profile() {
				return held.GetId(), nil
			}
		}
		return "", errors.Join(err, dropped)
	}
	return session, nil
}

// latest returns the newest session of the profile whose folder lies in dir, leaving out the sessions icebath runs for scheduled jobs,
// subagents and the task board, which a person does not continue, as SessionService.Continue does.
func (a *API) latest(ctx context.Context, cfg *config.Config, store sessions.Store, dir string) (*sessionsv1.Session, error) {
	listed, _, err := store.List(ctx, &sessionsv1.Filter{Profile: cfg.Profile(), Limit: 1, WorkspaceKey: workspaceOf(ctx, dir),
		ExcludeSources: []string{surface.Cron, surface.Subagent, surface.Kanban}})
	if err != nil {
		return nil, err
	}
	if len(listed) == 0 {
		return nil, missing("session_not_found", "No session works in %s, so there is none to continue. Start a new session instead.",
			fsx.Tilde(dir))
	}
	return listed[0], nil
}

// workspaceOf returns the workspace of folder on this computer, as SessionService matches a folder: the git checkout root that holds it,
// else the folder itself.
func workspaceOf(ctx context.Context, folder string) string {
	folder = filepath.Clean(fsx.ExpandHome(strings.TrimSpace(folder)))
	return cmp.Or(git.Root(ctx, folder, nil), folder)
}

// effortOf returns the reasoning effort of a run: the one effort names, checked as reasoning_effort is checked, else asked, the one the
// request's reasoning fields name. Two different efforts are refused.
func effortOf(asked, effort string) (string, error) {
	switch effort = strings.ToLower(strings.TrimSpace(effort)); {
	case effort == "":
		return asked, nil
	case !slices.Contains(provider.Efforts, effort):
		return "", &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_reasoning_effort", Param: "effort",
			Message: "Unsupported reasoning effort " + effort + ". Choose " + strs.Or(provider.Efforts) + "."}
	case asked != "" && asked != effort:
		return "", &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_reasoning_effort", Param: "effort",
			Message: "effort and reasoning_effort name different efforts. Send one of them."}
	}
	return effort, nil
}

// usageBlock returns what a run used as the runs API reports it: the prompt's tokens with its cache reads and writes, the output's with
// its reasoning, their parts, the model calls and the estimated cost in US dollars.
func usageBlock(used runner.Usage) map[string]any {
	input, output := used.Input+used.CacheRead+used.CacheWrite, used.Output+used.Reasoning
	block := map[string]any{"input_tokens": input, "output_tokens": output, "total_tokens": input + output,
		"cache_read_tokens": used.CacheRead, "cache_write_tokens": used.CacheWrite, "reasoning_tokens": used.Reasoning,
		"api_calls": used.Calls, "cost_status": cmp.Or(used.CostStatus, "unknown"), "cost_source": cmp.Or(used.CostSource, "none")}
	if used.Cost != 0 {
		block["estimated_cost_usd"] = used.Cost
	}
	return block
}

// validKey reports whether key consists of 0 to 255 printable ASCII non-whitespace characters.
func validKey(key string) bool {
	if len(key) > 255 {
		return false
	}
	for _, r := range key {
		if r < 0x21 || r > 0x7e {
			return false
		}
	}
	return true
}

// startRun starts an asynchronous run and immediately returns its run_id.
func (a *API) startRun(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	var raw json.RawMessage
	if err := Decode(w, r, &raw); err != nil {
		return err
	}
	var body runRequest
	if err := json.Unmarshal(raw, &body); err != nil {
		return unshaped()
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if !validKey(key) {
		return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_idempotency_key",
			Message: "Invalid Idempotency-Key. Send 1 to 255 printable ASCII characters without spaces."}
	}
	if input := bytes.TrimSpace(body.Input); len(input) == 0 || bytes.Equal(input, []byte("null")) {
		return invalid("Request is missing input.")
	}
	tuning, err := tuned(raw)
	if err != nil {
		return err
	}
	author, err := authorOf(body.Author)
	if err != nil {
		return err
	}
	scope, err := named(r, keyHeader)
	if err != nil {
		return err
	}
	if err := body.choice(scope); err != nil {
		return err
	}
	if tuning.effort, err = effortOf(tuning.effort, body.Effort); err != nil {
		return err
	}
	// Skipping approvals lowers a protection, so a run that asks for it is held as /yolo and AgentService.Send's yolo are, before
	// anything is reserved or run.
	if body.Yolo {
		refused := tools.GuardOf(r.Context())
		if refused == "" {
			if err := server.Demand(r.Context(), server.CanLower, "/yolo"); err != nil {
				refused = plain(err)
			}
		}
		if refused != "" {
			return &failure{Status: http.StatusForbidden, Kind: invalidRequest, Code: "yolo_refused", Message: refused}
		}
	}
	owner := ownerScope(cfg, r.Context())
	accepted := func(id, status string, replayed bool) {
		if replayed {
			w.Header().Set(replayedHeader, "true")
		}
		if scope != "" {
			w.Header().Set(keyHeader, scope)
		}
		Write(w, http.StatusAccepted, map[string]any{"run_id": id, "status": status, "replayed": replayed})
	}
	// A keyed start is reserved in the profile's state before anything runs, so an exact retry (in this process or another, before or
	// after a restart) replays the original run instead of starting a second one, and a changed payload under the same key is refused.
	held, done, err := a.reserve(r, cfg, "runs", raw, true, "idempotency_key_conflict", func(found replay) {
		var started struct {
			Run string `json:"run_id"`
		}
		json.Unmarshal(found.Body, &started)
		accepted(started.Run, a.runState(cfg, started.Run), true)
	})
	if err != nil || done {
		return err
	}
	defer held.drop()
	if err := a.refusing(cfg); err != nil {
		return err
	}
	ctx := r.Context()
	messages, err := inputMessages(body.Input, body.Instructions)
	if err != nil {
		return err
	}
	messages, explicit, err := withHistory(body.History, messages)
	if err != nil {
		return err
	}
	if explicit && body.chooses() {
		return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_session_choice",
			Message: "conversation_history starts a new session, so it takes no session_ref, continue_latest or continue_title. Keep " +
				"one of them."}
	}
	// A run sent to a session that already exists works in that session's folder, so a directory beside one is refused instead of
	// ignored. conversation_history starts a new session, which works in the directory.
	if !explicit && strings.TrimSpace(body.Directory) != "" && body.existing() {
		return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_directory", Param: "directory",
			Message: "A run sent to an existing session works in that session's folder, so it does not take a directory. Leave directory " +
				"out, or send continue_latest or a session_ref of latest to continue the newest session in a folder."}
	}
	asked, err := a.messages(ctx, cfg, messages)
	if err != nil {
		return err
	}
	store, err := a.runner.Store(cfg)
	if err != nil {
		return err
	}
	dir, err := a.folder(cfg, body.Directory)
	if err != nil {
		return err
	}
	var session string
	previous, given := strings.TrimSpace(body.Previous), strings.TrimSpace(body.Session)
	// The caller selected an existing session by id, by a stored response, by reference, folder or title, or by its session key.
	selected := given != "" || previous != "" || scope != "" || body.chooses()
	switch {
	case explicit && scope != "":
		// Starts a session seeded with conversation_history and advances the scoped key's generation.
		if session, err = a.retold(ctx, cfg, store, "key:"+scope, scope, sessions.DeriveTitle(asked.first, ""), asked.history); err != nil {
			return err
		}
	case explicit:
		if session, err = a.openIn(ctx, cfg, store, dir, scope, sessions.DeriveTitle(asked.first, ""), asked.history, false); err != nil {
			return err
		}
	case given != "":
		found, err := a.resolve(ctx, cfg, store, given)
		if err != nil {
			return err
		}
		session = found.GetId()
	case previous != "":
		before, ok := a.kept(cfg).Responses[previous]
		if !ok || before.Session == "" {
			return missing("response_not_found", "Previous response %s was not found.", previous)
		}
		found, err := a.resolve(ctx, cfg, store, before.Session)
		if err != nil {
			return err
		}
		session = found.GetId()
	case body.chooses():
		if session, err = a.chosen(ctx, cfg, store, body, dir); err != nil {
			return err
		}
	case scope != "":
		if session, err = a.conversing(ctx, cfg, store, "key:"+scope, scope, asked.first, nil, false); err != nil {
			return err
		}
	default:
		if session, err = a.openIn(ctx, cfg, store, dir, scope, sessions.DeriveTitle(asked.first, ""), asked.history, false); err != nil {
			return err
		}
	}
	model, route, launch := strs.Filled(strings.TrimSpace(body.Model), modelName(cfg)), a.route(cfg, body.Model, body.Provider, true),
		body.Overrides.launch()
	ask := asking{session: session, title: sessions.DeriveTitle(asked.first, ""), text: strs.Filled(strings.TrimSpace(asked.last.text), lookAt),
		media: asked.last.media, system: asked.system, route: route, tracked: true, model: model, tuning: tuning, author: author,
		origin: runsOrigin, launch: launch, yolo: body.Yolo, botless: botFields(route, asked.system, tuning, launched(launch), body.Yolo)}
	remember := func(id string) {
		started, _ := json.Marshal(map[string]any{"run_id": id})
		held.settle(http.StatusAccepted, nil, started)
	}
	// A message for a session the caller selected goes to the Bot Session as a bot delivery when that session is the Bot Session, so it
	// is never a second writer beside the bot lane. The delivery's receipt drives the run.
	if selected && !explicit {
		receipt, chats, ours, err := a.botAdmit(context.WithoutCancel(ctx), cfg, session, ask, 0)
		if err != nil {
			return err
		}
		if ours {
			run := a.botRun(cfg, chats, receipt, model, owner)
			remember(run.id)
			run.mu.Lock()
			status := run.status
			run.mu.Unlock()
			accepted(run.id, status, false)
			return nil
		}
	}
	// Detach from the HTTP request context so the run continues after the response is sent.
	t, err := a.begin(context.WithoutCancel(ctx), cfg, ask)
	if err != nil {
		return err
	}
	run := t.tracked
	remember(run.id)
	limit := cfg.GetInt(apiconfig.ToolOutputLimit)
	a.mu.Lock()
	a.detached++
	a.mu.Unlock()
	go func() {
		defer func() {
			a.mu.Lock()
			a.detached--
			a.lastDone = time.Now()
			a.mu.Unlock()
		}()
		follow := a.runner.Context()
		for {
			taken, over, err := t.steps.next(follow, time.Minute)
			for _, step := range taken {
				run.note(step, limit)
			}
			if over {
				break
			}
			if err != nil {
				// At shutdown the turn either ends here or is left for the next process, which then reports it. Once it is left there
				// is nothing more to follow.
				select {
				case <-t.done:
					follow = context.Background()
				case <-time.After(leftWait):
					return
				}
			}
		}
		reply := t.reply()
		used := t.used(context.Background())
		run.end(reply, a.inlined(cfg, reply.Text), &used)
	}()
	run.mu.Lock()
	status := run.status
	run.mu.Unlock()
	accepted(run.id, status, false)
	return nil
}

// runStatus returns the current state of a run.
func (a *API) runStatus(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	run, err := a.run(r, cfg)
	if err != nil {
		return err
	}
	Write(w, http.StatusOK, run.told())
	return nil
}

// runEvents streams run events over SSE, resuming after Last-Event-ID or last_seq if specified.
func (a *API) runEvents(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	run, err := a.run(r, cfg)
	if err != nil {
		return err
	}
	asked := strs.Filled(strings.TrimSpace(r.Header.Get("Last-Event-ID")), strings.TrimSpace(r.URL.Query().Get("last_seq")))
	next, resumed := 0, false
	if seen, err := strconv.Atoi(asked); err == nil && asked != "" {
		next, resumed = max(seen, -1)+1, true
	}
	defer a.attend()()
	out := events(w, nil)
	out.raw(": open\n\n")
	wake := make(chan struct{}, 1)
	run.mu.Lock()
	run.waiting[wake] = struct{}{}
	run.mu.Unlock()
	defer func() {
		run.mu.Lock()
		delete(run.waiting, wake)
		run.mu.Unlock()
	}()
	beat := time.NewTicker(keepalive)
	defer beat.Stop()
	for {
		run.mu.Lock()
		first, ended := run.first, run.ended
		var pending []map[string]any
		if next < first+len(run.events) {
			pending = slices.Clone(run.events[max(next-first, 0):])
		}
		run.mu.Unlock()
		// Notifies the client if requested sequence numbers have already been evicted.
		if next < first {
			gone := map[string]any{"event": "replay.truncated", "run_id": run.id, "timestamp": float64(time.Now().UnixMilli()) / 1000,
				"oldest_retained_seq": first}
			if resumed {
				gone["requested_seq"] = next - 1
			}
			if !out.send("", gone) {
				return nil
			}
			next = first
		}
		for _, event := range pending {
			numbered := map[string]any{"seq": next}
			for key, value := range event {
				numbered[key] = value
			}
			if !out.numbered(next, numbered) {
				return nil
			}
			next++
		}
		if ended {
			run.mu.Lock()
			read := next >= run.first+len(run.events)
			run.mu.Unlock()
			if read {
				out.raw(": stream closed\n\n")
				return nil
			}
			continue
		}
		select {
		case <-wake:
		case <-beat.C:
			if !out.beat() {
				return nil
			}
		case <-r.Context().Done():
			return nil
		}
	}
}

// going looks up a run and ensures it is active in this process.
func (a *API) going(r *http.Request, cfg *config.Config) (*tracked, error) {
	run, err := a.run(r, cfg)
	if err != nil {
		return nil, err
	}
	run.mu.Lock()
	ended := run.ended
	run.mu.Unlock()
	switch {
	case ended:
		return nil, inactive(run.id)
	case run.delivery != "":
		return nil, &failure{Status: http.StatusConflict, Kind: invalidRequest, Code: "run_in_bot_chat",
			Message: "Run " + run.id + " is a message the Bot Session is answering, so it takes no approvals, answers or steering here. " +
				"Open the Bot Session to answer it."}
	case !run.here:
		return nil, &failure{Status: http.StatusConflict, Kind: invalidRequest, Code: "run_elsewhere",
			Message: "Run " + run.id + " belongs to another icebath server process on this host. Send control requests to that server."}
	}
	return run, nil
}

// inactive returns a 409 Conflict failure for control requests on finished runs.
func inactive(id string) *failure {
	return &failure{Status: http.StatusConflict, Kind: invalidRequest, Code: "run_not_active",
		Message: "Run " + id + " has already finished. Start a new run."}
}

// agent returns the registered Agent capability or a 503 error if unavailable.
func (a *API) agent() (Agent, error) {
	agent, ok := capability[Agent](&a.Registry)
	if !ok {
		return nil, &failure{Status: http.StatusServiceUnavailable, Kind: serverError, Code: "agent_unavailable",
			Message: "Runs cannot be controlled in this server instance."}
	}
	return agent, nil
}

// runApproval resolves one or all pending approval prompts on an active run.
func (a *API) runApproval(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	run, err := a.going(r, cfg)
	if err != nil {
		return err
	}
	var body struct {
		Choice  string `json:"choice"`
		Request any    `json:"request_id"`
		All     any    `json:"all"`
		Every   any    `json:"resolve_all"`
	}
	if err := Decode(w, r, &body); err != nil {
		return err
	}
	choice, known := approvalWords()[strings.ToLower(strings.TrimSpace(body.Choice))]
	if !known {
		return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_approval_choice",
			Message: "Invalid approval choice. Choose once, session, always, or deny."}
	}
	wanted, named := body.Request.(string)
	if wanted = strings.TrimSpace(wanted); body.Request != nil && (!named || wanted == "" || len([]rune(wanted)) > 256) {
		return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_approval_request",
			Message: "Invalid request_id. Provide the id from an approval.request event."}
	}
	run.mu.Lock()
	waiting, session := slices.Clone(run.approvals), run.session
	run.mu.Unlock()
	var answered []runner.Approval
	switch {
	case wanted != "":
		answered = slices.DeleteFunc(waiting, func(approval runner.Approval) bool { return approval.ID != wanted })
	case Flag(body.All, false) || Flag(body.Every, false):
		answered = waiting
	case len(waiting) > 0:
		answered = waiting[:1]
	}
	if len(answered) == 0 {
		return &failure{Status: http.StatusConflict, Kind: invalidRequest, Code: "approval_not_active",
			Message: strings.TrimSpace("Run "+run.id+" has no pending approval "+wanted) + "."}
	}
	agent, err := a.agent()
	if err != nil {
		return err
	}
	resolved := 0
	var refused error
	for _, approval := range answered {
		if err := agent.Approve(r.Context(), session, approval.ID, choice); err != nil {
			if refused == nil {
				refused = err
			}
			continue
		}
		resolved++
	}
	// An approval the agent did not take is never counted as taken. When the agent refused every approval, the caller hears why: a store
	// refusal or outage answers with its own status, a permission refusal with 403, and any other refusal, such as a prompt answered
	// meanwhile, with 409.
	if resolved == 0 {
		if _, refusal := fault.Refused(refused); refusal || fault.StoreFailure(refused) {
			return refused
		}
		told := &failure{Status: http.StatusConflict, Kind: invalidRequest, Code: "approval_not_accepted",
			Message: "Run " + run.id + " did not take the approval. " + strs.Full(plain(refused))}
		if connect.CodeOf(refused) == connect.CodePermissionDenied {
			told.Status, told.Code = http.StatusForbidden, "approval_refused"
		}
		return told
	}
	answer := map[string]any{"object": "icebath.run.approval", "run_id": run.id, "choice": choice, "resolved": resolved}
	// With some approvals taken and some refused, the answer counts the refused approvals and says why the agent refused the first.
	if refused != nil {
		answer["unresolved"], answer["error"] = len(answered)-resolved, redact.Logged(strs.Full(plain(refused)))
	}
	run.event("approval.responded", map[string]any{"choice": choice, "resolved": resolved})
	Write(w, http.StatusOK, answer)
	return nil
}

// runClarify answers a pending clarification question on an active run.
func (a *API) runClarify(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	run, err := a.going(r, cfg)
	if err != nil {
		return err
	}
	var body struct {
		Question string          `json:"question_id"`
		Answer   json.RawMessage `json:"answer"`
	}
	if err := Decode(w, r, &body); err != nil {
		return err
	}
	var values []string
	var one string
	if json.Unmarshal(body.Answer, &one) == nil {
		values = []string{one}
	} else if json.Unmarshal(body.Answer, &values) != nil {
		return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_clarify_answer",
			Message: "Invalid answer. Send answer as a string or an array of selected choices."}
	}
	run.mu.Lock()
	asked, session := run.questions, run.session
	run.mu.Unlock()
	if asked == nil || len(asked.Questions) == 0 {
		return &failure{Status: http.StatusConflict, Kind: invalidRequest, Code: "clarify_not_active",
			Message: "Run " + run.id + " has no pending clarification question."}
	}
	question := strs.Filled(strings.TrimSpace(body.Question), asked.Questions[0].ID)
	if !slices.ContainsFunc(asked.Questions, func(q runner.Question) bool { return q.ID == question }) {
		return missing("question_not_found", "Run %s has no pending question %s.", run.id, question)
	}
	agent, err := a.agent()
	if err != nil {
		return err
	}
	if err := agent.Answer(r.Context(), session, asked.ID, question, values); err != nil {
		// A store refusal or outage answers with its own status, and an answer the agent did not take, such as one to questions answered
		// meanwhile, with 409.
		if _, refusal := fault.Refused(err); refusal || fault.StoreFailure(err) {
			return err
		}
		return &failure{Status: http.StatusConflict, Kind: invalidRequest, Code: "clarify_not_accepted",
			Message: "Run " + run.id + " did not take the answer. " + strs.Full(plain(err))}
	}
	run.event("clarify.responded", map[string]any{"question_id": question})
	Write(w, http.StatusOK, map[string]any{"object": "icebath.run.clarify", "run_id": run.id, "question_id": question, "accepted": true})
	return nil
}

// runSteer injects steering guidance into an active run.
func (a *API) runSteer(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	run, err := a.going(r, cfg)
	if err != nil {
		return err
	}
	var body struct {
		Input, Message, Text string
	}
	if err := Decode(w, r, &body); err != nil {
		return err
	}
	text := strs.Filled(body.Input, body.Message, body.Text)
	if text == "" {
		return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_steer_input",
			Message: "Request is missing guidance text. Provide input, message, or text."}
	}
	run.mu.Lock()
	session, status := run.session, run.status
	run.mu.Unlock()
	// A run that has not started has no reply to steer, and a stopping run is ending its reply. The agent sends guidance for a session
	// with no running reply as a new message outside the run (Agent.SteerMessage), so both are refused.
	switch status {
	case runQueued:
		return &failure{Status: http.StatusConflict, Kind: invalidRequest, Code: "run_not_started",
			Message: "Run " + run.id + " has not started yet, so there is no reply to steer. Steer it after its run.started event."}
	case runStopping:
		return &failure{Status: http.StatusConflict, Kind: invalidRequest, Code: "run_stopping",
			Message: "Run " + run.id + " is stopping, so there is no reply to steer. Start a new run."}
	}
	agent, err := a.agent()
	if err != nil {
		return err
	}
	if err := agent.Steer(r.Context(), session, text); err != nil {
		return &failure{Status: http.StatusConflict, Kind: invalidRequest, Code: "steer_not_accepted",
			Message: "Run " + run.id + " rejected steering input. " + strs.Full(err.Error())}
	}
	run.event("run.steered", map[string]any{"accepted": true})
	Write(w, http.StatusOK, map[string]any{"object": "icebath.run.steer", "run_id": run.id, "accepted": true})
	return nil
}

// runStop cancels an active run or returns the status of a completed run.
func (a *API) runStop(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	run, err := a.run(r, cfg)
	if err != nil {
		return err
	}
	run.mu.Lock()
	ended := run.ended
	if !ended {
		run.status = runStopping
	}
	run.mu.Unlock()
	if ended {
		Write(w, http.StatusOK, run.told())
		return nil
	}
	run.event("run.stopping", nil)
	switch {
	case run.cancel != nil:
		// A Bot Session run ends once its delivery is cancelled.
		run.cancel()
	case a.runner.Cancel(cfg.Profile(), strings.TrimPrefix(run.id, "run_")) != nil:
		// Cancel locally or write a stop signal for a run owned by another process.
		return inactive(run.id)
	}
	Write(w, http.StatusOK, map[string]any{"run_id": run.id, "status": runStopping})
	return nil
}

// runResolve marks an orphaned run from an exited process as cancelled, or rejects active runs with 409 Conflict.
func (a *API) runResolve(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	run, err := a.run(r, cfg)
	if err != nil {
		return err
	}
	run.mu.Lock()
	ended := run.ended
	run.mu.Unlock()
	if !ended {
		return &failure{Status: http.StatusConflict, Kind: invalidRequest, Code: "run_not_unknown",
			Message: "The run " + run.id + " is still running. Check its status at /v1/runs/" + run.id + "."}
	}
	told := run.told()
	told["resolved"] = true
	Write(w, http.StatusOK, told)
	return nil
}
