package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	memoryconfig "github.com/lotekrelay/icebath/v2/internal/memory/config"
	agentfailure "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Fork status constants. Refused forks append ":<reason>", and spawn failures use ForkError + ":spawn".
const (
	ForkDeferred   = "deferred"
	ForkRunning    = "running"
	ForkOK         = "ok"
	ForkCancelled  = "cancelled"
	ForkSuperseded = "superseded"
	ForkTimeout    = "timeout"
	ForkBudget     = "budget_exhausted"
	ForkError      = "error"
	ForkRefused    = "refused"
)

// Fork refusal reasons when a fork cannot run.
const (
	forkGone     = "parent_gone"
	forkMoved    = "runtime_changed"
	forkMixture  = "mixture"
	forkProvider = "agent_provider"
)

// forkTask is the base task identifier used for fork usage, logs, and auxiliary hooks.
const forkTask = "plugin_fork"

// Fork resource bounds for prompt length, duration, and iteration count.
const (
	MostForkPrompt     = 8192
	MostForkTimeout    = 30 * time.Minute
	forkIterations     = 8
	forkMostIterations = 16
)

// Fork scheduling and retention intervals.
const (
	forkDeferAge = 30 * time.Minute
	forkKept     = time.Hour
)

// forkTail is the number of recent session messages kept verbatim when summarizing history for another model.
const forkTail = 24

// Default input token budget limits for background reviews when unconfigured.
const (
	reviewShare = 0.75
	reviewCap   = 600_000
	reviewUnset = 120_000
)

// ForkSpec configures an extension-initiated session fork.
type ForkSpec struct {
	// Prompt appended as a user message after the session conversation.
	Prompt string
	// Allowed tool names from the extension's tools or user-granted tools (other calls are denied).
	Tools []string
	// Maximum model call rounds (defaults to 8 when 0, clamped to 1..16).
	Iterations int
	// Maximum total input tokens (defaults to the background review budget when 0).
	Budget int64
	// Extension helper task model to run the fork, or empty to use the session's model.
	Task string
	// Maximum wall-clock duration (0 means unlimited, capped at MostForkTimeout).
	Timeout time.Duration
	// Optional callback invoked with redacted JSON arguments before each allowed tool call runs.
	Hears func(ctx context.Context, fork, tool, arguments string)
	// Registers a callback invoked when the extension stops running for the profile, returning an unsubscribe function.
	Gone func(then func()) (stop func())
}

// Fork describes the state and result of an extension-started session fork.
type Fork struct {
	ID, Extension, Outcome string
	// Final response text, empty until the fork completes with text.
	Result string
	// Allowed tool names invoked by the fork, in call order.
	Actions []string
	// Session ID and profile being forked.
	Session, Profile string
}

// ErrNoFork is returned when a fork ID is unknown or expired past the retention window.
var ErrNoFork = errors.New("No fork with that ID is running here or ended within the last hour.")

// fork tracks the runtime state of an active or recently completed session fork.
type fork struct {
	id        string
	extension string
	outcome   string
	result    string
	actions   []string
	cancel    context.CancelFunc
	done      chan struct{}
	// Forked session ID, profile, and parent run.
	session, profile string
	run              *run
	// True once the fork moves past the deferred waiting state.
	launched bool
	// Target stop outcome requested before completion, or empty.
	stopped string
	// Completion timestamp, zero while active.
	ended time.Time
}

// forkTable stores active and recently completed forks indexed by ID.
type forkTable struct {
	mu   sync.Mutex
	byID map[string]*fork
}

// view returns a snapshot of the fork state. Requires forkTable.mu.
func (f *fork) view() Fork {
	return Fork{ID: f.id, Extension: f.extension, Outcome: f.outcome, Result: f.result, Actions: slices.Clone(f.actions), Session: f.session,
		Profile: f.profile}
}

// settle records the fork's final outcome and closes done once. Requires forkTable.mu.
func (f *fork) settle(outcome, result string, actions []string) {
	if !f.ended.IsZero() {
		return
	}
	f.outcome, f.result, f.actions, f.ended = outcome, result, actions, time.Now()
	close(f.done)
}

// stop cancels the fork with outcome, settling deferred forks immediately. Requires forkTable.mu.
func (f *fork) stop(outcome string) {
	if !f.ended.IsZero() {
		return
	}
	if f.stopped == "" {
		f.stopped = outcome
	}
	f.cancel()
	if !f.launched {
		f.settle(f.stopped, "", nil)
	}
}

// forkJob holds the resolved configuration and inputs for running a fork.
type forkJob struct {
	f      *fork
	prompt string
	// Sorted requested tool names and callback returning currently registered extension tools.
	asked []string
	own   func() ([]string, bool)
	// Execution limits: rounds, input token budget (0 for unlimited), and timeout (0 for unlimited).
	iterations int
	budget     int64
	timeout    time.Duration
	// Session's last request, route, and reasoning effort at fork creation.
	sent   *sentRequest
	effort string
	// Helper task name and target route when running on a different model than the session.
	task  string
	route provider.Route
	// True if the fork waits for an active local-model turn to finish before starting.
	deferred bool
	hears    func(ctx context.Context, fork, tool, arguments string)
	gone     func(then func()) (stop func())
}

// forkTag builds the origin tag for a fork's usage, run state, and logs.
func forkTag(extension string) string {
	return forkTask + ":" + extension
}

// StartFork launches a background fork of a session for an extension, sharing the session's prompt prefix when using the same model.
func (a *Agent) StartFork(ctx context.Context, cfg *config.Config, session, extension string, own func() ([]string, bool), spec ForkSpec) (Fork,
	error) {
	switch {
	case strings.TrimSpace(spec.Prompt) == "":
		return Fork{}, errors.New("A fork requires a prompt.")
	case utf8.RuneCountInString(spec.Prompt) > MostForkPrompt:
		return Fork{}, fmt.Errorf("A fork prompt cannot exceed %d characters.", MostForkPrompt)
	}
	r := a.here(session)
	if r == nil {
		return Fork{}, errors.New("The session has not made any model requests since icebath started, so there is nothing to fork yet. Try again after its next reply.")
	}
	profile := r.profileName()
	if cfg != nil && cfg.Profile() != profile {
		return Fork{}, errors.New("The session belongs to another profile.")
	}
	r.mu.Lock()
	sent, known := r.sent, r.known
	r.mu.Unlock()
	switch {
	case r.subagent() != nil:
		return Fork{}, errors.New("The session belongs to a subagent. Only top-level sessions can be forked.")
	case r.oneshot:
		return Fork{}, errors.New("The session handles a single query and cannot be forked.")
	case known != nil && surfaceOf(known) == "cron":
		return Fork{}, errors.New("The session runs a scheduled job and cannot be forked.")
	case sent == nil:
		return Fork{}, errors.New("The session has not made any model requests since icebath started, so there is nothing to fork yet. Try again after its next reply.")
	}
	settings := a.settings(r)
	var asked []string
	for _, name := range spec.Tools {
		if name = strings.TrimSpace(name); name != "" {
			asked = append(asked, name)
		}
	}
	asked = slices.Compact(slices.Sorted(slices.Values(asked)))
	held := a.forkable(settings, extension, profile, own)
	if refused := slices.DeleteFunc(slices.Clone(asked), func(name string) bool { return slices.Contains(held, name) }); len(refused) > 0 {
		return Fork{}, fmt.Errorf("A fork may call only tools registered by the extension or granted in Background run tools, "+
			"never tool search, another extension's tools, MCP tools, or subagent tools, so not %s.",
			strings.Join(refused, ", "))
	}
	tag := forkTag(extension)
	prompt := spec.Prompt
	if len(asked) > 0 {
		// Only inspect tool reachability here. No tools execute in this env, so skip cleanup.
		env, _, err := a.forkEnv(withFork(ctx, tag), r, settings, session, tag, sent.route)
		if err != nil {
			return Fork{}, err
		}
		bridged, unreached := a.forkReach(env, sent.request.Tools, asked)
		if len(unreached) > 0 {
			return Fork{}, fmt.Errorf("The session does not offer %s, so a fork cannot call them.", strings.Join(unreached, ", "))
		}
		if len(bridged) > 0 {
			prompt += forkBridgeNote(bridged, env)
		}
	}
	local, task, route := sent.route.Local, "", sent.route
	if spec.Task != "" {
		holding := auxiliary.Held(settings, a.providers, spec.Task)
		switch {
		case holding.Missing != "":
			log.Warn().Str("session", session).Str("task", spec.Task).Str("provider", holding.Missing).
				Msg("Fork helper task references a missing provider for this profile, using the session's model instead")
		case holding.Provider != "" && holding.Model != "" && (holding.Provider != sent.route.Provider || holding.Model != sent.route.Model):
			task, route = spec.Task, provider.Route{Provider: holding.Provider, Model: holding.Model}
			if instance, ok := a.providers.Instance(settings, holding.Provider); ok {
				local = instance.Spec.Local
			}
		}
	}
	iterations := spec.Iterations
	switch {
	case iterations == 0:
		iterations = forkIterations
	case iterations < 1:
		iterations = 1
	}
	job := &forkJob{prompt: prompt, asked: asked, own: own, iterations: min(iterations, forkMostIterations), budget: max(spec.Budget, 0),
		timeout: min(max(spec.Timeout, 0), MostForkTimeout), sent: sent, effort: a.effort(r), task: task, route: route, hears: spec.Hears,
		gone: spec.Gone}
	base, cancel := context.WithCancel(withFork(a.ctx, tag))
	f := &fork{id: "fork_" + strs.Random(6), extension: extension, cancel: cancel, done: make(chan struct{}), session: session,
		profile: profile, run: r, outcome: ForkRunning}
	job.f = f
	// Register under the run lock so fenceForks either finds this fork or runs before it starts.
	r.mu.Lock()
	job.deferred = local && r.busy
	if job.deferred {
		f.outcome = ForkDeferred
	}
	fenced := r.halt == hooks.StopAsked
	if !fenced {
		if r.forks == nil {
			r.forks = map[string]*fork{}
		}
		r.forks[f.id] = f
	}
	r.mu.Unlock()
	if fenced {
		cancel()
		a.forks.mu.Lock()
		defer a.forks.mu.Unlock()
		if a.forks.byID == nil {
			a.forks.byID = map[string]*fork{}
		}
		f.settle(ForkCancelled, "", nil)
		a.forks.byID[f.id] = f
		return f.view(), nil
	}
	a.forks.mu.Lock()
	if a.forks.byID == nil {
		a.forks.byID = map[string]*fork{}
	}
	now := time.Now()
	for id, kept := range a.forks.byID {
		if !kept.ended.IsZero() && now.Sub(kept.ended) > forkKept {
			delete(a.forks.byID, id)
		}
	}
	if job.deferred && f.ended.IsZero() {
		// Supersede any earlier deferred fork from the same extension on this session.
		for _, older := range a.forks.byID {
			if older.session == session && older.extension == extension && !older.launched && older.ended.IsZero() {
				older.stop(ForkSuperseded)
			}
		}
	}
	a.forks.byID[f.id] = f
	a.forks.mu.Unlock()
	if !a.aside(func() { a.runFork(base, job) }) {
		cancel()
		a.dropFork(r, f.id)
		a.forks.mu.Lock()
		f.settle(ForkError+":spawn", "", nil)
		a.forks.mu.Unlock()
	}
	a.forks.mu.Lock()
	defer a.forks.mu.Unlock()
	return f.view(), nil
}

// HelperTask returns the named helper task configured for cfg, or false if missing.
func (a *Agent) HelperTask(cfg *config.Config, name string) (auxiliary.Task, bool) {
	return a.auxiliary.TaskOf(cfg, name)
}

// LookFork returns the current state of the fork with the given ID, or false if unknown or expired.
func (a *Agent) LookFork(id string) (Fork, bool) {
	a.forks.mu.Lock()
	defer a.forks.mu.Unlock()
	f := a.forks.byID[id]
	if f == nil {
		return Fork{}, false
	}
	return f.view(), true
}

// WaitFork blocks until the fork finishes or ctx is cancelled, returning its latest state.
func (a *Agent) WaitFork(ctx context.Context, id string) (Fork, error) {
	a.forks.mu.Lock()
	f := a.forks.byID[id]
	a.forks.mu.Unlock()
	if f == nil {
		return Fork{}, ErrNoFork
	}
	select {
	case <-f.done:
	case <-ctx.Done():
	}
	a.forks.mu.Lock()
	defer a.forks.mu.Unlock()
	return f.view(), nil
}

// CancelFork cancels the fork with the given ID if it has not yet finished.
func (a *Agent) CancelFork(id string) bool {
	a.forks.mu.Lock()
	defer a.forks.mu.Unlock()
	f := a.forks.byID[id]
	if f == nil || !f.ended.IsZero() {
		return false
	}
	f.stop(ForkCancelled)
	return true
}

// fenceForks cancels active and deferred extension forks for the session when a new turn begins.
func (a *Agent) fenceForks(r *run) {
	r.mu.Lock()
	held := r.forks
	r.forks = nil
	r.mu.Unlock()
	session := r.sessionID()
	a.forks.mu.Lock()
	defer a.forks.mu.Unlock()
	for _, f := range held {
		f.stop(ForkCancelled)
	}
	for _, f := range a.forks.byID {
		if f.session == session && f.run != r {
			f.stop(ForkCancelled)
		}
	}
}

// forkWait bounds how long a turn an integration started lets the session's running background work finish, over the whole turn.
const forkWait = 2 * time.Minute

// awaitForks lets the session's running extension forks finish before a turn an integration's message started, instead of cancelling
// them with the very message that may report on them. The caller fences whatever still runs. The wait lasts at most forkWait over the
// whole turn and ends at once when a person's input is queued behind the turn or steered or redirected into it, when the turn is
// stopped and when icebath stops. A fork deferred until the session goes idle is not waited for, since no turn brings that idle. It
// returns ctx carrying the wait, so the turn's hooks let other background work of the session finish by the same rule
// (hooks.BackgroundWait), and the function that ends the wait, which the caller runs when the turn ends.
func (a *Agent) awaitForks(ctx context.Context, r *run) (context.Context, func()) {
	wait, end := context.WithTimeout(ctx, forkWait)
	r.mu.Lock()
	r.unwait = end
	// A person's input that reached the session before the wait began ends it at once, and so does a stop already under way.
	if a.stopping.Load() || slices.ContainsFunc(r.queue, personal) || r.redirect != nil ||
		slices.ContainsFunc(r.steering, func(s *steer) bool { return s.from == fromPerson && s.of == nil && s.to == nil }) {
		r.endWait()
	}
	r.mu.Unlock()
	unwait := func() {
		end()
		r.mu.Lock()
		r.unwait = nil
		r.mu.Unlock()
	}
	// shown marks a hook's wait for other background work of the session (hooks.BackgroundWaiting), such as the memory review, as the
	// turn's work, as the fork wait below is, and shows the session what the turn waits for.
	shown := func(what string) func() {
		working := r.progress.begin()
		r.waiting(what)
		return sync.OnceFunc(func() {
			r.waiting("")
			working()
		})
	}
	waits := hooks.WithBackgroundWaiting(hooks.WithBackgroundWait(ctx, wait.Done()), shown)
	session := r.sessionID()
	// running returns a fork of the session still running, nil when none is, and how many are.
	running := func() (*fork, int) {
		a.forks.mu.Lock()
		defer a.forks.mu.Unlock()
		var first *fork
		count := 0
		for _, f := range a.forks.byID {
			if f.session == session && f.ended.IsZero() && f.outcome != ForkDeferred {
				count++
				if first == nil {
					first = f
				}
			}
		}
		return first, count
	}
	f, count := running()
	if f == nil || wait.Err() != nil {
		return waits, unwait
	}
	log.Info().Str("session", session).Msgf("Turn waits for %s of the session before starting", strs.Count(count, "background fork"))
	// The wait is work the turn does on purpose, so neither the liveness watchdog nor a chat waiting behind the reply counts it as a
	// stall, and the session shows what it waits for.
	working := r.progress.begin()
	r.waiting(fmt.Sprintf("Waiting for %s of this session to finish...", strs.Count(count, "background task")))
	defer func() {
		r.waiting("")
		working()
	}()
	for f != nil {
		select {
		case <-f.done:
			f, _ = running()
		case <-wait.Done():
			log.Info().Str("session", session).Msg("Background work of the session still runs, so the turn supersedes it")
			return waits, unwait
		}
	}
	return waits, unwait
}

// personal reports whether q is input a person sent, not a notice, an automated prompt or a message an integration sent.
func personal(q queued) bool {
	return q.mine() && !q.waiting
}

// queuedBehind ends the background wait of a turn an integration started when q is a person's input queued behind it (r.mu held).
func (r *run) queuedBehind(q queued) {
	if personal(q) {
		r.endWait()
	}
}

// endWait ends the background wait of the turn an integration started in r, if one waits (r.mu held).
func (r *run) endWait() {
	if r.unwait != nil {
		r.unwait()
	}
}

// stopForks cancels all forks for the session when the user stops the run.
func (a *Agent) stopForks(r *run) {
	session := r.sessionID()
	r.mu.Lock()
	held := r.forks
	r.forks = nil
	r.mu.Unlock()
	a.forks.mu.Lock()
	defer a.forks.mu.Unlock()
	for _, f := range held {
		f.stop(ForkCancelled)
	}
	for _, f := range a.forks.byID {
		if f.run == r || f.session == session {
			f.stop(ForkCancelled)
		}
	}
}

// dropFork removes a fork ID from the parent run's active fork map.
func (a *Agent) dropFork(r *run, id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.forks, id)
}

// forkable returns sorted tools allowed in an extension fork, excluding MCP, tool search, and delegation tools.
func (a *Agent) forkable(settings *config.Config, extension, profile string, own func() ([]string, bool)) []string {
	if own == nil {
		return nil
	}
	registered, running := own()
	if !running {
		return nil
	}
	table, _ := settings.Get(extensionsconfig.ForkTools).(map[string]any)
	granted := cast.ToStringSlice(table[extension])
	agents := delegates{a}.Tools()
	// Exclude tools handled specially by the session (MCP, search, and delegation) regardless of registration source.
	served := func(name string, def tools.Def) bool {
		return def.MCP != "" || name == tools.SearchTool || name == tools.DescribeTool || name == tools.CallTool ||
			slices.ContainsFunc(agents, func(d tools.Def) bool { return d.Name == name })
	}
	var out []string
	for _, name := range registered {
		if def, ok := a.forkDef(name, profile); ok && def.Extension == extension && !served(name, def) {
			out = append(out, name)
		}
	}
	for _, name := range granted {
		if def, ok := a.forkDef(name, profile); ok && def.Extension == "" && !served(name, def) {
			out = append(out, name)
		}
	}
	// A fork cannot reach the user, so it may not call a tool that waits on an answer from them.
	out = slices.DeleteFunc(out, func(name string) bool {
		def, _ := a.forkDef(name, profile)
		return def.Unforked
	})
	return slices.Compact(slices.Sorted(slices.Values(out)))
}

// forkDef looks up the tool definition for name matching profile or global scope.
func (a *Agent) forkDef(name, profile string) (tools.Def, bool) {
	for _, def := range a.tools.Tools() {
		if def.Name == name && (def.Profile == "" || def.Profile == profile) {
			return def, true
		}
	}
	return tools.Def{}, false
}

// forkEnv builds a non-interactive tool environment for a fork, returning a cleanup function.
func (a *Agent) forkEnv(ctx context.Context, r *run, settings *config.Config, session, tag string, route provider.Route) (*tools.Env, func(),
	error) {
	env, done, err := a.Bind(ctx, settings, session, "", "background run: "+tag)
	if err != nil {
		return nil, nil, err
	}
	env.Clarify, env.Notify, env.Yield = nil, nil, nil
	env.Window = a.window(ctx, settings, route)
	return env, done, nil
}

// forkReach partitions requested tools into deferred tools reachable via tool_call and unreachable tools.
func (a *Agent) forkReach(env *tools.Env, sent []map[string]any, asked []string) (bridged []tools.Def, unreached []string) {
	advertised := map[string]bool{}
	for _, definition := range sent {
		if name := definitionName(definition); name != "" {
			advertised[name] = true
		}
	}
	var deferred []tools.Def
	if advertised[tools.CallTool] {
		if assembly := a.tools.Assemble(env, a.tools.Offered(env)); assembly.On {
			deferred = assembly.Deferred
		}
	}
	for _, name := range asked {
		if advertised[name] {
			continue
		}
		if at := slices.IndexFunc(deferred, func(def tools.Def) bool { return def.Name == name }); at >= 0 {
			bridged = append(bridged, deferred[at])
			continue
		}
		unreached = append(unreached, name)
	}
	return bridged, unreached
}

// definitionName extracts the tool name from an OpenAI or provider tool schema map.
func definitionName(definition map[string]any) string {
	if function, ok := definition["function"].(map[string]any); ok {
		if name, ok := function["name"].(string); ok {
			return name
		}
	}
	name, _ := definition["name"].(string)
	return name
}

// forkBridgeNote appends instructions for calling deferred tools through tool_call with their parameter schemas.
func forkBridgeNote(defs []tools.Def, env *tools.Env) string {
	defs = slices.Clone(defs)
	slices.SortFunc(defs, func(x, y tools.Def) int { return strings.Compare(x.Name, y.Name) })
	names := make([]string, len(defs))
	parts := make([]string, len(defs))
	for i, def := range defs {
		parameters, _ := def.For(env)["parameters"].(map[string]any)
		if parameters == nil {
			parameters = map[string]any{}
		}
		var data bytes.Buffer
		encoder := json.NewEncoder(&data)
		encoder.SetEscapeHTML(false)
		if encoder.Encode(parameters) != nil {
			data.Reset()
			data.WriteString("{}")
		}
		names[i], parts[i] = def.Name, def.Name+" "+strings.TrimSpace(data.String())
	}
	return "\n\nCall " + strings.Join(names, ", ") + " through " + tools.CallTool + " with name=<tool> and arguments matching its parameters: " +
		strings.Join(parts, "; ") + "."
}

// forkDenied formats the tool-denial error returned to the fork model.
func forkDenied(allowed []string, tool string) string {
	list := "no tools"
	if len(allowed) > 0 {
		list = strings.Join(allowed, ", ")
	}
	return "This background task may only call: " + list + ". " + tool + " was denied. Do not retry it."
}

// forkPrefix returns the conversation prefix up to the last completed assistant reply to preserve prompt caching.
func forkPrefix(messages []*sessionsv1.Message) []*sessionsv1.Message {
	if settled := settledPrefix(messages); len(settled) > 0 {
		return settled
	}
	head := 0
	for head < len(messages) && messages[head].GetRole() == sessionsv1.Role_ROLE_SYSTEM {
		head++
	}
	return slices.Clone(messages[:head])
}

// forkDigest summarizes older messages into one user message while keeping the most recent forkTail messages verbatim.
func forkDigest(messages []*sessionsv1.Message) []*sessionsv1.Message {
	tail := forkTail
	for len(messages) > tail && messages[len(messages)-tail].GetRole() == sessionsv1.Role_ROLE_TOOL {
		tail++
	}
	if len(messages) <= tail {
		return messages
	}
	var lines []string
	for _, m := range messages[:len(messages)-tail] {
		text := strings.ReplaceAll(strings.TrimSpace(m.GetText()), "\n", " ")
		switch m.GetRole() {
		case sessionsv1.Role_ROLE_USER:
			if text != "" {
				lines = append(lines, "USER: "+strs.Head(text, 300))
			}
		case sessionsv1.Role_ROLE_ASSISTANT:
			if calls := m.GetToolCalls(); len(calls) > 0 {
				names := make([]string, len(calls))
				for i, call := range calls {
					names[i] = cmp.Or(call.GetName(), "?")
				}
				lines = append(lines, "ASSISTANT[tools: "+strings.Join(names, ", ")+"]")
			}
			if text != "" {
				lines = append(lines, "ASSISTANT: "+strs.Head(text, 200))
			}
		}
	}
	digest := "[Earlier conversation digest: older turns summarized to bound initial request cost on the routed model. Recent turns " +
		"follow verbatim below.]\n" + strings.Join(lines, "\n")
	return append([]*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: digest}}, messages[len(messages)-tail:]...)
}

// forkRun creates a detached run attributed to the extension fork for usage tracking and helper calls. It routes as r does now: the
// model r chose, which can differ from the one its record names, such as after the provider it chose was removed, so the fork's helper
// calls fall back as the session's own do.
func (a *Agent) forkRun(r *run, tag string) *run {
	r.mu.Lock()
	known, named, model := r.known, r.provider, r.model
	r.mu.Unlock()
	if known == nil {
		known = &sessionsv1.Session{Id: r.sessionID(), Profile: r.profileName()}
	}
	fr := a.detached(known)
	fr.forkTag = tag
	fr.mu.Lock()
	fr.provider, fr.model = named, model
	fr.mu.Unlock()
	return fr
}

// forkSpend tracks token and call counts across a fork's model requests.
type forkSpend struct {
	calls                    int
	input, cacheRead, output int64
}

func (s *forkSpend) add(usage *provider.Usage) {
	s.calls++
	if usage != nil {
		s.input += usage.Prompt()
		s.cacheRead += usage.CacheRead
		s.output += usage.Output
	}
}

// forkCut answers every tool call in a fork reply that ended at the output limit, since none of them is run.
const forkCut = "This call did not run: the reply was cut off at the output limit before its arguments were complete. Send the call again " +
	"with shorter arguments, and split large content across several calls."

// forkCall executes a single model turn for a fork. The reply carries the finish reason the provider gave.
type forkCall func(ctx context.Context, messages []*sessionsv1.Message, offered []map[string]any) (*sessionsv1.Message, error)

// runFork executes the fork lifecycle: waiting for deferred idle if needed, running model/tool rounds, and recording the final outcome.
func (a *Agent) runFork(base context.Context, job *forkJob) {
	f, r := job.f, job.f.run
	defer f.cancel()
	defer a.dropFork(r, f.id)
	// If the owning extension unloads while waiting or running, cancel the fork.
	if job.gone != nil {
		stop := job.gone(func() {
			a.forks.mu.Lock()
			defer a.forks.mu.Unlock()
			f.stop(ForkCancelled)
		})
		defer stop()
	}
	if job.deferred {
		aged := time.NewTimer(forkDeferAge)
		defer aged.Stop()
		select {
		case <-base.Done():
			a.forks.mu.Lock()
			f.stop(ForkCancelled)
			a.forks.mu.Unlock()
			return
		case <-r.idled():
		case <-aged.C:
		}
	}
	a.forks.mu.Lock()
	if f.stopped != "" || !f.ended.IsZero() {
		f.settle(f.stopped, "", nil)
		a.forks.mu.Unlock()
		return
	}
	f.launched, f.outcome = true, ForkRunning
	a.forks.mu.Unlock()
	ctx := base
	if job.timeout > 0 {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(base, job.timeout)
		defer stop()
	}
	started, tag := time.Now(), forkTag(f.extension)
	fr := a.forkRun(r, tag)
	settings := a.settings(fr)
	var spend forkSpend
	outcome, text, actions := a.forkRefusal(r, job), "", []string(nil)
	if outcome == "" {
		outcome, text, actions = a.forkRounds(ctx, job, r, fr, settings, &spend)
	}
	outcome = a.forkEnded(f, base, ctx, outcome)
	if text != "" {
		text = terminal.RedactReply(settings, text)
	}
	a.forks.mu.Lock()
	f.settle(outcome, text, actions)
	a.forks.mu.Unlock()
	log.Info().Str("session", f.session).Msg(fmt.Sprintf("Session fork ended: extension=%s outcome=%s tools=%s calls=%d in=%d cache_read=%d out=%d "+
		"latency=%.1fs origin=%s", f.extension, outcome, cmp.Or(strings.Join(actions, ","), "-"), spend.calls, spend.input, spend.cacheRead,
		spend.output, time.Since(started).Seconds(), fr.forkTag))
}

// forkRefusal checks whether the session state or route changed in a way that prevents starting the fork.
func (a *Agent) forkRefusal(r *run, job *forkJob) string {
	if a.here(job.f.session) != r {
		return ForkRefused + ":" + forkGone
	}
	if job.task != "" {
		return ""
	}
	sent := job.sent
	if sent.request.Session != nil || a.transports.Holds(sent.route) {
		return ForkRefused + ":" + forkProvider
	}
	if r.stands() == StandsMixture {
		return ForkRefused + ":" + forkMixture
	}
	_, route, err := a.current(r)
	if err != nil || route.Provider != sent.route.Provider || route.Model != sent.route.Model || route.BaseURL != sent.route.BaseURL ||
		route.Mode != sent.route.Mode || a.effort(r) != job.effort {
		return ForkRefused + ":" + forkMoved
	}
	return ""
}

// forkEnded resolves the final fork outcome from timeout, stop reason, or round result.
func (a *Agent) forkEnded(f *fork, base, ctx context.Context, outcome string) string {
	a.forks.mu.Lock()
	stopped := f.stopped
	a.forks.mu.Unlock()
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded) && base.Err() == nil:
		return ForkTimeout
	case stopped != "":
		return stopped
	case base.Err() != nil:
		return ForkCancelled
	}
	return outcome
}

// forkRounds runs the fork's model and tool loop until completion, budget exhaustion, or iteration limit.
func (a *Agent) forkRounds(ctx context.Context, job *forkJob, r, fr *run, settings *config.Config, spend *forkSpend) (string, string,
	[]string) {
	f, sent, route := job.f, job.sent, job.sent.route
	tag := fr.forkTag
	env, done, err := a.forkEnv(ctx, r, settings, f.session, tag, sent.route)
	if err != nil {
		log.Warn().Str("session", f.session).Str("extension", f.extension).Err(err).Msg("Session fork could not initialize tools")
		return ForkError, "", nil
	}
	// Release tool state only when one or more tools ran.
	ran := false
	defer func() {
		if ran {
			done()
		}
	}()
	allowed := slices.DeleteFunc(slices.Clone(job.asked), func(name string) bool {
		return !slices.Contains(a.forkable(settings, f.extension, f.profile, job.own), name)
	})
	// Apply per-turn tool guardrails scoped to this fork.
	defs := make(map[string]tools.Def, len(allowed))
	for _, name := range allowed {
		if def, ok := a.forkDef(name, f.profile); ok {
			defs[name] = def
		}
	}
	guard := newGuardrails(guardLimits(settings, env.Platform), defs)
	// Extensions can lower, but not exceed, the user's background review budget.
	bound := a.reviewBound(ctx, settings, job.route)
	if job.budget > 0 {
		bound = min(bound, job.budget)
	}
	asked := sent.request
	uses := func(messages []*sessionsv1.Message) []string {
		return slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(asked.DataUse), contexts.DataUse(messages)...))))
	}
	prefix := forkPrefix(asked.Messages)
	var call forkCall
	var messages []*sessionsv1.Message
	summaryTools := true
	if job.task == "" {
		_, _, err := a.current(r)
		if err != nil {
			return ForkRefused + ":" + forkMoved, "", nil
		}
		client, err := a.transports.Client(route)
		if err != nil {
			log.Warn().Str("session", f.session).Str("extension", f.extension).Err(err).Msg("Session fork could not reach the session's model")
			return ForkError, "", nil
		}
		messages = append(prefix, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: job.prompt})
		// Omit tools when requesting a summary on Responses and Messages transports.
		summaryTools = route.Mode != provider.ModeCodexResponses && route.Mode != provider.ModeAnthropicMessages
		call = func(ctx context.Context, messages []*sessionsv1.Message, offered []map[string]any) (*sessionsv1.Message, error) {
			sending := a.healRequest(r, settings, a.routeImages(r, route, messages))
			request := &provider.Request{Model: asked.Model, Messages: sending, Tools: offered, Temperature: asked.Temperature,
				MaxTokens: asked.MaxTokens, Reasoning: asked.Reasoning, SessionID: asked.SessionID, CacheScope: asked.CacheScope,
				StaticSystemPrefix: asked.StaticSystemPrefix, WebSearch: asked.WebSearch, Extra: asked.Extra, Config: asked.Config,
				Source: asked.Source, SessionSystem: asked.SessionSystem, CacheTier: asked.CacheTier, DataUse: uses(messages)}
			watched := a.forkPre(ctx, settings, f, tag, spend.calls+1, route, request)
			began := time.Now()
			response, err := client.Stream(ctx, request, func(provider.StreamEvent) error { return nil })
			a.forkPost(ctx, settings, watched, request, response, err)
			if err != nil {
				return nil, err
			}
			a.countReply(fr, route, tag, response, time.Since(began))
			spend.add(response.Usage)
			response.Message.FinishReason = response.FinishReason
			return response.Message, nil
		}
	} else {
		head := 0
		for head < len(prefix) && prefix[head].GetRole() == sessionsv1.Role_ROLE_SYSTEM {
			head++
		}
		messages = append(slices.Clone(prefix[:head]), forkDigest(prefix[head:])...)
		messages = append(messages, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: job.prompt})
		// Attribute helper usage to the session's primary model context.
		main := sent.route
		if _, current, err := a.current(r); err == nil {
			main = current
		}
		helpers := a.helpers(fr, settings, main)
		helpers.Used = func(_ string, used provider.Route, usage provider.Usage) {
			a.countUsage(fr, used, tag, &usage, 0)
			spend.add(&usage)
		}
		summaryTools = false
		call = func(ctx context.Context, messages []*sessionsv1.Message, offered []map[string]any) (*sessionsv1.Message, error) {
			answer, err := helpers.Ask(ctx, auxiliary.Request{Task: job.task, Messages: messages, Tools: offered, DataUse: uses(messages)})
			if err != nil {
				return nil, err
			}
			return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: answer.Text, Reasoning: answer.Reasoning,
				ToolCalls: answer.Calls, FinishReason: answer.Finish}, nil
		}
	}
	var actions []string
	for round := 0; ; round++ {
		if round == job.iterations {
			return ForkOK, a.forkSummary(ctx, f, call, messages, asked.Tools, summaryTools, job.iterations), actions
		}
		// This checks the input token budget between rounds so the active call completes cleanly.
		if spend.input >= bound {
			return ForkBudget, "", actions
		}
		reply, err := call(ctx, messages, asked.Tools)
		if err != nil {
			if ctx.Err() == nil {
				log.Warn().Str("session", f.session).Str("extension", f.extension).Err(err).Msg("Session fork model call failed")
			}
			return ForkError, "", actions
		}
		calls := reply.GetToolCalls()
		if len(calls) == 0 {
			return ForkOK, strings.TrimSpace(transport.StripReasoning(reply.GetText())), actions
		}
		messages = append(messages, reply)
		for _, c := range calls {
			// Stop executing remaining tool calls once cancelled or expired.
			if ctx.Err() != nil {
				return ForkCancelled, "", actions
			}
			name, arguments := tools.Called(c.GetName(), c.GetArguments())
			result := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: c.GetId(), ToolName: c.GetName(),
				Text: forkDenied(allowed, name)}
			switch {
			case reply.GetFinishReason() == "length":
				// Reply hit the output limit, so tool call arguments may be truncated.
				result.Text = forkCut
			case slices.Contains(allowed, name):
				actions, ran = append(actions, name), true
				a.forkHeard(ctx, job, settings, name, arguments)
				result.Text, result.Media, result.DataUse = a.forkTool(ctx, env, settings, f, c, name, arguments, guard)
			}
			messages = append(messages, result)
		}
		if ctx.Err() != nil {
			return ForkCancelled, "", actions
		}
		guard.mu.Lock()
		halt := guard.halt
		guard.mu.Unlock()
		if halt != nil {
			title := halt.tool
			if def, ok := defs[halt.tool]; ok {
				title = def.Label()
			}
			return ForkOK, haltReply(*halt, title), actions
		}
	}
}

// reviewBound returns the fork input token limit from settings or a fraction of the model context window.
func (a *Agent) reviewBound(ctx context.Context, settings *config.Config, route provider.Route) int64 {
	if bound := settings.GetInt(auxiliary.Task{Name: memoryconfig.ReviewTask}.Key(memoryconfig.ReviewBudget)); bound > 0 {
		return int64(bound)
	}
	if window := a.window(ctx, settings, route); window > 0 {
		return int64(min(reviewCap, max(1, int(float64(window)*reviewShare))))
	}
	return reviewUnset
}

// forkSummary requests a final summary without tool calls when the iteration limit is reached.
func (a *Agent) forkSummary(ctx context.Context, f *fork, call forkCall, messages []*sessionsv1.Message, offered []map[string]any,
	keep bool, limit int) string {
	messages = append(slices.Clone(messages), &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: summaryRequest})
	if !keep {
		offered = nil
	}
	for range 2 {
		reply, err := call(ctx, messages, offered)
		if err != nil {
			if ctx.Err() == nil {
				log.Warn().Str("session", f.session).Str("extension", f.extension).Err(err).Msg("Session fork could not generate a summary")
			}
			return agentfailure.Site(agentfailure.NoSummary, agentfailure.Fields{Limit: limit})
		}
		if text := strings.TrimSpace(transport.StripReasoning(reply.GetText())); text != "" {
			return text
		}
	}
	return agentfailure.Site(agentfailure.NoSummary, agentfailure.Fields{Limit: limit})
}

// forkHeard notifies the extension listener with redacted tool arguments before a tool executes.
func (a *Agent) forkHeard(ctx context.Context, job *forkJob, settings *config.Config, tool, arguments string) {
	if job.hears == nil {
		return
	}
	var args map[string]any
	if json.Unmarshal([]byte(cmp.Or(strings.TrimSpace(arguments), "{}")), &args) != nil || args == nil {
		args = map[string]any{}
	}
	if def, ok := a.forkDef(tool, job.f.profile); ok && def.Shown != nil {
		args = def.Shown(settings, args)
	}
	data, err := json.Marshal(redact.Structured(job.f.profile, args))
	if err != nil {
		data = []byte("{}")
	}
	job.hears(ctx, job.f.id, tool, string(data))
}

// forkTool executes one allowed tool call inside the fork's guardrails and fences untrusted outputs.
func (a *Agent) forkTool(ctx context.Context, env *tools.Env, settings *config.Config, f *fork, call *sessionsv1.ToolCall,
	tool, arguments string, guard *guardrails) (string, []*sessionsv1.Media, []string) {
	_, limit := toolLimits(settings)
	def, known := guard.defs[tool]
	if known {
		switch {
		case def.Timeout < 0:
			limit = 0
		case def.Timeout > limit:
			limit = def.Timeout
		}
	}
	if limit > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, limit)
		defer cancel()
	}
	run := &tools.Call{Name: tool, RawArgs: arguments, ToolCallID: call.GetId(), SessionID: f.session, Env: env,
		Screen: guard.screen(def, tool, nil)}
	if !known || !a.tools.Offers(env, tool) {
		return a.tools.Dispatch(ctx, run), run.Media, dataUse(nil, run.DataUse)
	}
	text := a.tools.Whole(ctx, def, run)
	if run.Refused {
		return text, run.Media, dataUse(nil, run.DataUse)
	}
	broke, _ := tools.Failure(def, text)
	reference, after := guard.fold(tool, run.Args, text, call.GetId(), broke || tools.Failed(text), len(run.Media) > 0)
	if reference != "" {
		text = reference
		a.tools.Replaced(env.Config, f.session, call.GetId(), text)
	} else {
		kept := tools.KeptContext(ctx, def, run, text)
		if kept != text {
			a.tools.Replaced(env.Config, f.session, call.GetId(), kept)
		}
		text = kept
		guard.kept(call.GetId(), text)
	}
	text += after
	if def.Untrusted {
		var threats []string
		if text, threats = untrusted(a.prompts.Scanner(), def, text); len(threats) > 0 {
			a.prompts.Report(ctx, prompt.Found{Profile: env.Config.Profile(), Session: f.session, Source: prompt.SourceTool,
				From: "output from " + def.Label() + " in a background run of extension " + f.extension, Threats: threats, Did: prompt.DidFence})
		}
	}
	return text, run.Media, dataUse(nil, run.DataUse)
}

// forkWatch tracks timing and metadata for auxiliary hook callbacks around a fork model call.
type forkWatch struct {
	base    hooks.Auxiliary
	started time.Time
	route   provider.Route
}

// forkPre fires pre_auxiliary_call for a fork model request and returns watch state if hooks are listening.
func (a *Agent) forkPre(ctx context.Context, settings *config.Config, f *fork, tag string, count int, route provider.Route,
	request *provider.Request) *forkWatch {
	if a.hooks == nil || !a.hooks.Has(settings, hooks.PreAuxiliaryCall) && !a.hooks.Has(settings, hooks.PostAuxiliaryCall) {
		return nil
	}
	started := time.Now()
	w := &forkWatch{started: started, route: route, base: hooks.Auxiliary{Session: f.session, Task: f.session, Job: tag,
		ID: f.id + ":" + strconv.Itoa(count), Count: count, Model: request.Model, Provider: route.Provider, BaseURL: route.Shown(),
		Mode: string(route.Mode), Streamed: true, Started: float64(started.UnixNano()) / 1e9, Messages: len(request.Messages),
		DataUse: slices.Clone(request.DataUse)}}
	if a.hooks.Has(settings, hooks.PreAuxiliaryCall) {
		chars := hooks.Chars(request.Messages)
		var limit *int
		if request.MaxTokens > 0 {
			limit = &request.MaxTokens
		}
		a.hooks.Fire(ctx, settings, hooks.AuxRequest{Auxiliary: w.base, Sent: hooks.Messages(request.Messages), System: hooks.System(request.Messages),
			Tools: len(request.Tools), Tokens: chars / 4, Chars: chars, MaxTokens: limit, Body: hooks.RequestView(settings, request)})
	}
	return w
}

// forkPost fires post_auxiliary_call with latency, usage, and cost or error details for a fork model call.
func (a *Agent) forkPost(ctx context.Context, settings *config.Config, w *forkWatch, request *provider.Request, response *provider.Response,
	err error) {
	if w == nil || !a.hooks.Has(settings, hooks.PostAuxiliaryCall) {
		return
	}
	ended := time.Now()
	event := hooks.AuxResponse{Auxiliary: w.base, Finished: float64(ended.UnixNano()) / 1e9, Duration: max(ended.Sub(w.started).Seconds(), 0)}
	switch {
	case err != nil:
		kind := "Exception"
		var failure *provider.APIError
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			kind = "TimeoutError"
		case errors.Is(err, context.Canceled):
			kind = "CancelledError"
		case errors.As(err, &failure) && failure.Kind == provider.ErrNetwork:
			kind = "ConnectionError"
		case errors.As(err, &failure):
			kind = "APIError"
		}
		event.Error, event.ErrorType = hooks.Optional(kind+": "+err.Error()), &kind
	case response != nil:
		message := response.Message
		event.Finish, event.Answering = hooks.Optional(response.FinishReason), hooks.Optional(cmp.Or(response.Model, request.Model))
		event.Usage, event.Body = hooks.UsageOf(response.Usage), hooks.ResponseView(settings, request.Model, response)
		event.Chars, event.ToolCalls = len([]rune(message.GetText())), len(message.GetToolCalls())
		if catalog := a.models.Host(); catalog != nil && response.Usage != nil {
			priced := catalog.Cost(ctx, settings, w.route, *response.Usage)
			event.Cost = hooks.Priced(priced.USD, priced.Parts, priced.Status, priced.Source)
		}
	}
	a.hooks.Fire(context.WithoutCancel(ctx), settings, event)
}
