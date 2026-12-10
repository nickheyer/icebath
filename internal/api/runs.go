package api

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	apiconfig "github.com/nickheyer/icebath/v2/internal/api/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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

// Retention bounds for in-memory run events and completed run records.
const (
	eventLimit = 5000
	runKept    = time.Hour
	runLimit   = 500
)

// approvalWords normalizes client approval responses to canonical choices.
var approvalWords = map[string]string{"once": "once", "approve": "once", "approved": "once", "allow": "once", "yes": "once", "y": "once",
	"session": "session", "always": "always", "deny": "deny", "denied": "deny", "reject": "deny", "rejected": "deny", "no": "deny", "n": "deny"}

// tracked stores live state and buffered events for an asynchronous API run.
type tracked struct {
	id, profile, model string
	created            time.Time
	turn               *turn

	mu      sync.Mutex
	session string
	status  string
	updated time.Time
	// Pending approval and clarification prompts.
	approvals []runner.Approval
	questions *runner.Questions
	// Sequential event buffer and subscriber wakeup channels when recorded is true.
	recorded bool
	events   []map[string]any
	first    int
	last     string
	waiting  map[chan struct{}]struct{}
	// Final outcome populated once the run completes.
	ended  bool
	output string
	used   *usage
	reply  runner.Reply
}

// event appends a run event and wakes any active SSE listeners.
func (t *tracked) event(name string, fields map[string]any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.last, t.updated = name, time.Now()
	if !t.recorded {
		return
	}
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
			if t.turn != nil {
				started["title"], started["label"], started["emoji"] = t.turn.api.shown(call.GetName(), arguments)
			}
			t.event("tool.started", started)
		}
	case step.Message != nil && step.Message.GetRole() == sessionsv1.Role_ROLE_TOOL:
		t.event("tool.completed", map[string]any{"tool": step.Message.GetToolName(), "tool_call_id": step.Message.GetToolCallId(),
			"failed": step.Message.GetFailed(), "result": clipped(step.Message.GetText(), limit)})
	}
}

// end records the final run status, output, and token usage.
func (t *tracked) end(reply runner.Reply, output string, used *usage) {
	status := runCompleted
	switch reason, completed := finished(reply); {
	case reason == "cancelled", reply.Stopped:
		status = runCancelled
	case !completed:
		status = runFailed
	}
	t.mu.Lock()
	t.ended, t.status, t.reply, t.output, t.used = true, status, reply, output, used
	t.approvals, t.questions = nil, nil
	if reply.Session != "" {
		t.session = reply.Session
	}
	t.mu.Unlock()
	t.event("run."+status, t.outcome())
}

// outcome builds the terminal summary fields for a finished run.
func (t *tracked) outcome() map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := map[string]any{"completed": t.status == runCompleted, "partial": t.status != runCompleted && strings.TrimSpace(t.output) != "",
		"interrupted": t.status == runCancelled, "output": t.output, "session_id": t.session}
	// Runs reconstructed from runner history omit usage, which is stored only on the session.
	if t.used != nil {
		out["usage"] = map[string]any{"input_tokens": t.used.Input, "output_tokens": t.used.Output, "total_tokens": t.used.Input + t.used.Output}
	}
	if t.reply.Failure != "" {
		out["error"] = t.reply.Failure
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
	ended := t.ended
	t.mu.Unlock()
	if ended {
		for key, value := range t.outcome() {
			out[key] = value
		}
	}
	return out
}

// track registers a new async run and prunes old completed entries beyond runLimit or runKept.
func (a *API) track(cfg *config.Config, t *turn, model, session string, recorded bool) *tracked {
	run := &tracked{id: "run_" + t.run.ID, profile: cfg.Profile(), model: model, created: time.Now(), updated: time.Now(), turn: t,
		session: session, status: runQueued, recorded: recorded, waiting: map[chan struct{}]struct{}{}}
	a.mu.Lock()
	a.live[run.id] = run
	// Evict earlier completed runs past runLimit, then drop expired runs.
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
	a.mu.Unlock()
	run.event("run.queued", nil)
	return run
}

// run looks up a run by ID from active tracked runs, live runner records, or recent history.
func (a *API) run(cfg *config.Config, id string) (*tracked, error) {
	a.mu.Lock()
	run := a.live[id]
	a.mu.Unlock()
	if run != nil && run.profile == cfg.Profile() {
		return run, nil
	}
	// Marks abandoned runs left by exited processes as cancelled so they appear in Recent, and leaves active remote runs as running.
	for _, record := range a.runner.Live(cfg.Profile()) {
		if "run_"+record.ID != id || record.Source != Source {
			continue
		}
		if record.State == runner.Left && a.runner.Settle(cfg.Profile(), record.ID, cutOff) {
			break
		}
		return &tracked{id: id, profile: cfg.Profile(), model: modelName(cfg), created: record.Started, updated: record.Started,
			session: record.Session, status: runRunning, last: "run.started", waiting: map[chan struct{}]struct{}{}}, nil
	}
	for _, record := range a.runner.Recent(cfg.Profile()) {
		if "run_"+record.ID == id && record.Source == Source {
			kept := &tracked{id: id, profile: cfg.Profile(), model: modelName(cfg), created: record.Started, updated: record.Ended,
				session: record.Session, waiting: map[chan struct{}]struct{}{}}
			kept.end(record.Reply, a.inlined(cfg, record.Reply.Text), nil)
			kept.updated = record.Ended
			return kept, nil
		}
	}
	return nil, missing("run_not_found", "Run %s was not found.", id)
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
	scope, err := named(r, keyHeader)
	if err != nil {
		return err
	}
	accepted := func(id string, replayed bool) {
		if replayed {
			w.Header().Set(replayedHeader, "true")
		}
		if scope != "" {
			w.Header().Set(keyHeader, scope)
		}
		Write(w, http.StatusAccepted, map[string]any{"run_id": id, "status": "started", "replayed": replayed})
	}
	// Replay matching Idempotency-Key requests or reject mismatched payloads with 409 Conflict.
	var compact bytes.Buffer
	if json.Compact(&compact, raw) != nil {
		compact.Write(raw)
	}
	sum := sha256.Sum256(append([]byte(scope+"\x00"), compact.Bytes()...))
	fingerprint, slot := hex.EncodeToString(sum[:]), "runs\x00"+key
	if key != "" {
		var before replay
		release, done, err := a.take(r.Context(), cfg.Profile()+"\x00"+slot, func() bool {
			var ok bool
			before, ok = a.replayed(cfg, slot)
			return ok
		})
		if err != nil {
			return err
		}
		if done {
			if before.Fingerprint != fingerprint {
				return &failure{Status: http.StatusConflict, Kind: invalidRequest, Code: "idempotency_key_conflict",
					Message: "The Idempotency-Key was already used for a different request. Use a new key for this request."}
			}
			var started struct {
				Run string `json:"run_id"`
			}
			json.Unmarshal(before.Body, &started)
			accepted(started.Run, true)
			return nil
		}
		defer release()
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
	asked, err := a.messages(ctx, cfg, messages)
	if err != nil {
		return err
	}
	store, err := a.runner.Store(cfg)
	if err != nil {
		return err
	}
	var session string
	switch previous, given := strings.TrimSpace(body.Previous), strings.TrimSpace(body.Session); {
	case explicit && scope != "":
		// Starts a session seeded with conversation_history and advances the scoped key's generation.
		if session, err = a.retold(ctx, cfg, store, "key:"+scope, scope, sessions.DeriveTitle(asked.first, ""), asked.history); err != nil {
			return err
		}
	case explicit:
		if session, err = a.open(ctx, cfg, store, scope, sessions.DeriveTitle(asked.first, ""), asked.history, false); err != nil {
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
	case scope != "":
		if session, err = a.conversing(ctx, cfg, store, "key:"+scope, scope, asked.first, nil, false); err != nil {
			return err
		}
	default:
		if session, err = a.open(ctx, cfg, store, scope, sessions.DeriveTitle(asked.first, ""), asked.history, false); err != nil {
			return err
		}
	}
	model := strs.Filled(strings.TrimSpace(body.Model), modelName(cfg))
	// Detach from the HTTP request context so the run continues after the response is sent.
	t, err := a.begin(context.WithoutCancel(ctx), cfg, asking{session: session, title: sessions.DeriveTitle(asked.first, ""),
		text:  strs.Filled(strings.TrimSpace(asked.last.text), lookAt),
		media: asked.last.media, system: asked.system, route: a.route(cfg, body.Model, body.Provider), tracked: true, model: model, tuning: tuning})
	if err != nil {
		return err
	}
	run := t.tracked
	if key != "" {
		started, _ := json.Marshal(map[string]any{"run_id": run.id})
		a.keep(cfg, func(state *kept) {
			state.Replays[slot] = replay{Fingerprint: fingerprint, Status: http.StatusAccepted, Body: started, At: time.Now()}
		})
	}
	limit := cfg.GetInt(apiconfig.ToolOutputLimit)
	go func() {
		for {
			taken, over, _ := t.steps.next(context.Background(), time.Minute)
			if over {
				break
			}
			for _, step := range taken {
				run.note(step, limit)
			}
		}
		reply := t.run.Reply
		used := t.used(context.Background())
		run.end(reply, a.inlined(cfg, reply.Text), &used)
	}()
	accepted(run.id, false)
	return nil
}

// runStatus returns the current state of a run.
func (a *API) runStatus(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	run, err := a.run(cfg, r.PathValue("run_id"))
	if err != nil {
		return err
	}
	Write(w, http.StatusOK, run.told())
	return nil
}

// runEvents streams run events over SSE, resuming after Last-Event-ID or last_seq if specified.
func (a *API) runEvents(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	run, err := a.run(cfg, r.PathValue("run_id"))
	if err != nil {
		return err
	}
	asked := strs.Filled(strings.TrimSpace(r.Header.Get("Last-Event-ID")), strings.TrimSpace(r.URL.Query().Get("last_seq")))
	next, resumed := 0, false
	if seen, err := strconv.Atoi(asked); err == nil && asked != "" {
		next, resumed = max(seen, -1)+1, true
	}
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
func (a *API) going(cfg *config.Config, id string) (*tracked, error) {
	run, err := a.run(cfg, id)
	if err != nil {
		return nil, err
	}
	run.mu.Lock()
	ended := run.ended
	run.mu.Unlock()
	switch {
	case ended:
		return nil, inactive(id)
	case run.turn == nil:
		return nil, &failure{Status: http.StatusConflict, Kind: invalidRequest, Code: "run_elsewhere",
			Message: "Run " + id + " belongs to another icebath server process on this host. Send control requests to that server."}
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
	run, err := a.going(cfg, r.PathValue("run_id"))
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
	choice, known := approvalWords[strings.ToLower(strings.TrimSpace(body.Choice))]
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
	for _, approval := range answered {
		if err := agent.Approve(r.Context(), session, approval.ID, choice); err == nil {
			resolved++
		}
	}
	run.event("approval.responded", map[string]any{"choice": choice, "resolved": resolved})
	Write(w, http.StatusOK, map[string]any{"object": "icebath.run.approval", "run_id": run.id, "choice": choice, "resolved": resolved})
	return nil
}

// runClarify answers a pending clarification question on an active run.
func (a *API) runClarify(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	run, err := a.going(cfg, r.PathValue("run_id"))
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
		return err
	}
	run.event("clarify.responded", map[string]any{"question_id": question})
	Write(w, http.StatusOK, map[string]any{"object": "icebath.run.clarify", "run_id": run.id, "question_id": question, "accepted": true})
	return nil
}

// runSteer injects steering guidance into an active run.
func (a *API) runSteer(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	run, err := a.going(cfg, r.PathValue("run_id"))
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
	agent, err := a.agent()
	if err != nil {
		return err
	}
	run.mu.Lock()
	session := run.session
	run.mu.Unlock()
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
	run, err := a.run(cfg, r.PathValue("run_id"))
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
	// Cancel locally or write a stop signal for a run owned by another process.
	if err := a.runner.Cancel(cfg.Profile(), strings.TrimPrefix(run.id, "run_")); err != nil {
		return inactive(run.id)
	}
	Write(w, http.StatusOK, map[string]any{"run_id": run.id, "status": runStopping})
	return nil
}

// runResolve marks an orphaned run from an exited process as cancelled, or rejects active runs with 409 Conflict.
func (a *API) runResolve(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	run, err := a.run(cfg, r.PathValue("run_id"))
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
