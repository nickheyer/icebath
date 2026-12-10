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

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
	agentfailure "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How a fork stands: waiting for its session to go quiet, running, and how it ended. A refused fork is ForkRefused, a colon and the reason,
// and one whose run could not be started is ForkError, a colon and spawn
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

// Why a fork is refused as it starts: its session no longer runs here, the session's model or effort changed since the fork was asked for,
// the session answers through a mixture of models, or its provider runs its own tools
const (
	forkGone     = "parent_gone"
	forkMoved    = "runtime_changed"
	forkMixture  = "mixture"
	forkProvider = "agent_provider"
)

// Task a fork's usage, its log line and the hooks of helper models name it by, with the extension after a colon
const forkTask = "plugin_fork"

// Bounds of a fork: characters of its prompt, its longest wall clock, its rounds of model calls when it names none and at most
const (
	MostForkPrompt     = 8192
	MostForkTimeout    = 30 * time.Minute
	forkIterations     = 8
	forkMostIterations = 16
)

// Longest a fork waits for its session to go quiet before it starts anyway, and how long a fork that ended is kept to be looked at
const (
	forkDeferAge = 30 * time.Minute
	forkKept     = time.Hour
)

// Messages of the session a fork on another model than the session's keeps as they are, the older ones told in one message
const forkTail = 24

// Input tokens a fork may send in all when the profile sets no bound for its background reviews: a share of the fork's model's window, at
// most the cap, and the bound when the window is not known, as the reviews take it
const (
	reviewShare = 0.75
	reviewCap   = 600_000
	reviewUnset = 120_000
)

// What an extension asks a fork of a session to do
type ForkSpec struct {
	// What the fork is to do, sent after the session's conversation as a message of the user
	Prompt string
	// Tools it may call, of those the extension registered and those the user grants it. Any other call is denied
	Tools []string
	// Rounds of model calls, 8 when 0, from 1 to 16
	Iterations int
	// Input tokens it may send in all, at most the bound of background reviews, which applies when 0
	Budget int64
	// Helper task of the extension whose model runs the fork, one the extension owns as its caller checked. The session's own model when
	// empty or when the task names the session's model
	Task string
	// Longest it may run, no limit when 0 and MostForkTimeout at most
	Timeout time.Duration
	// Hears each call the fork makes of a tool it may call, as it starts: the fork, the tool and the call's arguments as JSON with secrets
	// masked. nil hears none
	Hears func(ctx context.Context, fork, tool, arguments string)
	// Arranges for then to run once the extension no longer runs for the profile, such as once it was turned off or removed, and gives what
	// lets go of that. nil for none
	Gone func(then func()) (stop func())
}

// A fork an extension started, as it stands
type Fork struct {
	ID, Extension, Outcome string
	// Its final text, empty until it ended with one
	Result string
	// Tools it called, of those it may call, in order
	Actions []string
	// Session it forks and the profile of that session
	Session, Profile string
}

// ErrNoFork refuses a fork id that no fork started here has, or of a fork that ended long enough ago to be let go of
var ErrNoFork = errors.New("No fork with that id runs here or ended within the last hour.")

// A fork of a session that an extension started, and how it ended. Its fields past done are read and written under the agent's fork table
type fork struct {
	id        string
	extension string
	outcome   string
	result    string
	actions   []string
	cancel    context.CancelFunc
	done      chan struct{}
	// Session it forks, the profile of that session, and the run it was started from
	session, profile string
	run              *run
	// It started, rather than only waiting for its session to go quiet
	launched bool
	// Outcome it ends with since it was asked to stop, empty while nothing asked it to
	stopped string
	// When it ended, zero while it has not
	ended time.Time
}

// Forks started in this process, by id
type forkTable struct {
	mu   sync.Mutex
	byID map[string]*fork
}

// The fork as it stands, the table's lock held
func (f *fork) view() Fork {
	return Fork{ID: f.id, Extension: f.extension, Outcome: f.outcome, Result: f.result, Actions: slices.Clone(f.actions), Session: f.session,
		Profile: f.profile}
}

// Ends the fork with the outcome, its text and the tools it called, once, the table's lock held
func (f *fork) settle(outcome, result string, actions []string) {
	if !f.ended.IsZero() {
		return
	}
	f.outcome, f.result, f.actions, f.ended = outcome, result, actions, time.Now()
	close(f.done)
}

// Asks the fork to stop with the outcome, the table's lock held: one that has not started ends with it at once, a running one once its run
// sees it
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

// What a fork carries from where it was asked for to where it runs
type forkJob struct {
	f      *fork
	prompt string
	// Tools asked for, sorted, and what gives the tools the extension registered now, false once it no longer runs
	asked []string
	own   func() ([]string, bool)
	// Bounds of its run: rounds, input tokens (0 for none) and wall clock (0 for none)
	iterations int
	budget     int64
	timeout    time.Duration
	// The session's last request and route, and the effort the session ran with as the fork was asked for
	sent   *sentRequest
	effort string
	// Helper task whose route runs the fork on another model than the session's, empty to run on the session's own request. And the route of
	// the model the fork runs on, the provider and model alone for such a task
	task  string
	route provider.Route
	// It waits for its session to go quiet before it starts
	deferred bool
	hears    func(ctx context.Context, fork, tool, arguments string)
	gone     func(then func()) (stop func())
}

// Tag of the forks of the extension, which their usage, their run and their log line carry
func forkTag(extension string) string {
	return forkTask + ":" + extension
}

// Starts a fork of a session of the profile for the extension in the background: its agent runs the prompt over the session's last request,
// which keeps the provider's prompt cache, with the tools asked for of those the extension may hold, every approval denied, bounded by
// rounds of model calls, input tokens and a wall clock. It runs on the model of a helper task of the extension when the task names another
// model than the session's, over a digest of the conversation. On a local model while the session replies it waits for the reply to end,
// a newer fork of the extension waiting so in its place. The session's next turn cancels it. own gives the tools the extension registered
// for the profile, false once it no longer runs, read now and again as the fork starts. Refused in words when the session can't be forked or
// a tool asked for can't be held or is not offered in the session
func (a *Agent) StartFork(ctx context.Context, cfg *config.Config, session, extension string, own func() ([]string, bool), spec ForkSpec) (Fork,
	error) {
	switch {
	case strings.TrimSpace(spec.Prompt) == "":
		return Fork{}, errors.New("A fork needs a prompt.")
	case utf8.RuneCountInString(spec.Prompt) > MostForkPrompt:
		return Fork{}, fmt.Errorf("A fork's prompt has %d characters at most.", MostForkPrompt)
	}
	r := a.here(session)
	if r == nil {
		return Fork{}, errors.New("The session has not asked its model anything since icebath started, so there is nothing to fork yet. Ask " +
			"again after its next reply.")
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
		return Fork{}, errors.New("The session belongs to a subagent, and only a session of its own can be forked.")
	case r.oneshot:
		return Fork{}, errors.New("The session answers one query and ends, so it can't be forked.")
	case known != nil && surfaceOf(known) == "cron":
		return Fork{}, errors.New("The session runs a scheduled job, which nobody attends, so it can't be forked.")
	case sent == nil:
		return Fork{}, errors.New("The session has not asked its model anything since icebath started, so there is nothing to fork yet. Ask " +
			"again after its next reply.")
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
		return Fork{}, fmt.Errorf("A fork may call only the tools the extension registered and those its user grants it in Background run "+
			"tools, never a tool of tool search, of another extension, of an MCP server or one that starts subagents, so not %s.",
			strings.Join(refused, ", "))
	}
	tag := forkTag(extension)
	prompt := spec.Prompt
	if len(asked) > 0 {
		// Nothing runs in this environment, so the tools of the session are not let go of after it
		env, _, err := a.forkEnv(withFork(ctx, tag), r, settings, session, tag, sent.route)
		if err != nil {
			return Fork{}, err
		}
		bridged, unreached := a.forkReach(env, sent.request.Tools, asked)
		if len(unreached) > 0 {
			return Fork{}, fmt.Errorf("The session is not offered %s, so a fork of it can't call them.", strings.Join(unreached, ", "))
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
				Msg("The helper task a fork asked for names a provider this profile no longer has, so the fork runs on the session's own model")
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
	// The fork joins the run's forks under the run's lock, so the next turn's fence either finds it or comes after it was asked for. A fork
	// of a reply the user stopped is cancelled before it starts, as the stop cancelled those it found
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
		// A newer fork of the extension waiting for the session to go quiet takes the place of the one that waited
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

// Helper task of the profile of the settings by its name, false when the profile has none
func (a *Agent) HelperTask(cfg *config.Config, name string) (auxiliary.Task, bool) {
	return a.auxiliary.TaskOf(cfg, name)
}

// The fork with the id as it stands, false when no fork started here has it or it ended more than an hour ago
func (a *Agent) LookFork(id string) (Fork, bool) {
	a.forks.mu.Lock()
	defer a.forks.mu.Unlock()
	f := a.forks.byID[id]
	if f == nil {
		return Fork{}, false
	}
	return f.view(), true
}

// Waits until the fork with the id ended or the context did, then gives it as it stands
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

// Cancels the fork with the id: one waiting for its session ends cancelled at once, a running one once its run sees it. Whether it had not
// ended yet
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

// Cancels every fork the session's extensions started, as the session's next turn starts: those waiting for the session to go quiet end
// cancelled at once, running ones once their run sees it. Forks started from an earlier run of the session are cancelled too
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

// Cancels every fork of the session, as the user's stop of the session reaches the work it started: those waiting for the session to go
// quiet end cancelled at once, running ones once their run sees it. A fork asked for after the stop, of the reply it stopped, is cancelled
// as it is asked for (StartFork)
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

// Takes the fork out of the forks of the run it was started from
func (a *Agent) dropFork(r *run, id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.forks, id)
}

// Tools a fork of the extension may hold now, sorted: of those own gives, each whose tool the session would run is the extension's own, and of
// those the user grants the extension, each that is a tool of icebath. Never a tool of another extension or of an MCP server, never a tool of
// tool search, which reaches other tools, and never one that hands work to subagents, which would run outside the fork's limits. None once the
// extension no longer runs, its grants with it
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
	// A name the session serves other than as the tool of its definition: a tool of an MCP server, of tool search, or one the agent serves
	// itself, such as delegate_task, however the name was registered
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
	return slices.Compact(slices.Sorted(slices.Values(out)))
}

// Tool of the name the sessions of the profile run, the first registered of those for the profile or for every profile
func (a *Agent) forkDef(name, profile string) (tools.Def, bool) {
	for _, def := range a.tools.Tools() {
		if def.Name == name && (def.Profile == "" || def.Profile == profile) {
			return def, true
		}
	}
	return tools.Def{}, false
}

// The environment a fork's tools run in: the session's own, as its own calls get it, with nobody asked anything, every approval refused for
// the context's fork, nothing sent to the session later, and the window of the route's model, which sizes tool search as the session's turns
// size it. Its second answer lets go of what the tools kept for the run
func (a *Agent) forkEnv(ctx context.Context, r *run, settings *config.Config, session, tag string, route provider.Route) (*tools.Env, func(),
	error) {
	env, done, err := a.Bind(ctx, settings, session, "", "a background run of "+tag)
	if err != nil {
		return nil, nil, err
	}
	env.Clarify, env.Notify, env.Yield = nil, nil, nil
	env.Window = a.window(ctx, settings, route)
	return env, done, nil
}

// Of the tools asked for, those the session reaches only through tool_call while tool search keeps them out of its requests, and those it
// reaches neither way: not in the request it sent, and not found by its search or the request carries no tool_call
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

// Name of a tool as a request's definition of it gives it, empty for one that names none
func definitionName(definition map[string]any) string {
	if function, ok := definition["function"].(map[string]any); ok {
		if name, ok := function["name"].(string); ok {
			return name
		}
	}
	name, _ := definition["name"].(string)
	return name
}

// The line a fork's prompt ends with when tool search keeps tools it may call out of the session's requests: they are called through
// tool_call, with the parameters tool_call checks them against, so tool_search and tool_describe are never needed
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

// Answer to a call of a tool a fork may not call
func forkDenied(allowed []string, tool string) string {
	list := "no tools"
	if len(allowed) > 0 {
		list = strings.Join(allowed, ", ")
	}
	return "This background task may only call: " + list + ". " + tool + " was denied; do not retry it."
}

// The fork's start: the session's last request cut back to the model's last finished reply, which keeps the prefix the provider's prompt
// cache holds, or to its system prompt alone when the request holds no such reply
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

// The conversation for a fork on another model than the session's, whose cache is cold there: its last messages as they are, from one that
// is no tool result, and those before them told in one message of the user, a line each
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
	digest := "[Earlier conversation digest: older turns summed up to bound the cost of the first request on the routed model. Recent turns " +
		"follow verbatim below.]\n" + strings.Join(lines, "\n")
	return append([]*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: digest}}, messages[len(messages)-tail:]...)
}

// The run a fork counts its usage and asks helper models under: the session as its record gives it, tagged as the extension's fork
func (a *Agent) forkRun(r *run, tag string) *run {
	r.mu.Lock()
	known := r.known
	r.mu.Unlock()
	if known == nil {
		known = &sessionsv1.Session{Id: r.sessionID(), Profile: r.profileName()}
	}
	fr := a.detached(known)
	fr.forkTag = tag
	return fr
}

// What a fork's model calls took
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

// One model call of a fork over the messages, offered the tools, giving the model's reply
type forkCall func(ctx context.Context, messages []*sessionsv1.Message, offered []map[string]any) (*sessionsv1.Message, error)

// Runs the fork: once its session went quiet when it waits for that, refused when its session no longer runs here or can't serve it as asked,
// then its rounds of model calls and of the tools it may call, the summary the model is asked for at the last round, and the outcome, text
// and tools called it ends with
func (a *Agent) runFork(base context.Context, job *forkJob) {
	f, r := job.f, job.f.run
	defer f.cancel()
	defer a.dropFork(r, f.id)
	// An extension that no longer runs takes its forks with it, waiting or running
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

// Why the fork can't run as it starts, as its outcome, empty when it can: its session no longer runs here on the run it was asked from, and
// for a fork on the session's own request, a provider that runs its own tools, a mixture of models, or a model, address, kind or effort that
// changed since the fork was asked for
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

// The outcome a fork ends with: timeout once its wall clock ran out, the outcome it was stopped with, cancelled once icebath closes, otherwise
// how its rounds came out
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

// The fork's rounds: its model asked over the conversation, the tools it calls that it may call run and the others denied, until it answers
// in text, its rounds run out and it is asked to sum up, its input tokens passed its budget, or a call failed. The outcome, final text and the
// tools it called
func (a *Agent) forkRounds(ctx context.Context, job *forkJob, r, fr *run, settings *config.Config, spend *forkSpend) (string, string,
	[]string) {
	f, sent, route := job.f, job.sent, job.sent.route
	tag := fr.forkTag
	env, done, err := a.forkEnv(ctx, r, settings, f.session, tag, sent.route)
	if err != nil {
		log.Warn().Str("session", f.session).Str("extension", f.extension).Err(err).Msg("A session fork could not set up its tools")
		return ForkError, "", nil
	}
	// What the tools kept for the session is let go of as its own calls let go of it, once the fork ran a tool
	ran := false
	defer func() {
		if ran {
			done()
		}
	}()
	allowed := slices.DeleteFunc(slices.Clone(job.asked), func(name string) bool {
		return !slices.Contains(a.forkable(settings, f.extension, f.profile, job.own), name)
	})
	// The fork's calls are checked as the session's own calls are, by guardrails of its own that take its rounds as one turn
	defs := make(map[string]tools.Def, len(allowed))
	for _, name := range allowed {
		if def, ok := a.forkDef(name, f.profile); ok {
			defs[name] = def
		}
	}
	guard := newGuardrails(guardLimits(settings, env.Platform), defs)
	// The user's bound for background reviews, which an extension can lower and never raise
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
		instance, _, err := a.current(r)
		if err != nil {
			return ForkRefused + ":" + forkMoved, "", nil
		}
		client, err := a.transports.Client(route)
		if err != nil {
			log.Warn().Str("session", f.session).Str("extension", f.extension).Err(err).Msg("A session fork could not reach the session's model")
			return ForkError, "", nil
		}
		messages = append(prefix, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: job.prompt})
		// The responses and messages wires are asked to sum up with no tools at all, as the session's own turns ask them
		summaryTools = route.Mode != provider.ModeCodexResponses && route.Mode != provider.ModeAnthropicMessages
		call = func(ctx context.Context, messages []*sessionsv1.Message, offered []map[string]any) (*sessionsv1.Message, error) {
			sending := a.healRequest(r, settings, a.routeImages(r, instance.Spec, messages))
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
			return response.Message, nil
		}
	} else {
		head := 0
		for head < len(prefix) && prefix[head].GetRole() == sessionsv1.Role_ROLE_SYSTEM {
			head++
		}
		messages = append(slices.Clone(prefix[:head]), forkDigest(prefix[head:])...)
		messages = append(messages, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: job.prompt})
		// The helper models follow the session's main model, which the task's own route stands in for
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
				ToolCalls: answer.Calls}, nil
		}
	}
	var actions []string
	for round := 0; ; round++ {
		if round == job.iterations {
			return ForkOK, a.forkSummary(ctx, f, call, messages, asked.Tools, summaryTools, job.iterations), actions
		}
		// The input budget is read between rounds, so the request that passes it completes and no other goes out
		if spend.input >= bound {
			return ForkBudget, "", actions
		}
		reply, err := call(ctx, messages, asked.Tools)
		if err != nil {
			if ctx.Err() == nil {
				log.Warn().Str("session", f.session).Str("extension", f.extension).Err(err).Msg("A model call of a session fork failed")
			}
			return ForkError, "", actions
		}
		calls := reply.GetToolCalls()
		if len(calls) == 0 {
			return ForkOK, strings.TrimSpace(transport.StripReasoning(reply.GetText())), actions
		}
		messages = append(messages, reply)
		for _, c := range calls {
			// A fork stopped, cancelled or out of time starts no more of its calls
			if ctx.Err() != nil {
				return ForkCancelled, "", actions
			}
			name, arguments := tools.Called(c.GetName(), c.GetArguments())
			result := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: c.GetId(), ToolName: c.GetName(),
				Text: forkDenied(allowed, name)}
			if slices.Contains(allowed, name) {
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

// Most input tokens a fork may send by the bound the profile sets for its background reviews, otherwise a share of the window of the
// fork's model
func (a *Agent) reviewBound(ctx context.Context, settings *config.Config, route provider.Route) int64 {
	if bound := settings.GetInt(auxiliary.Task{Name: memoryconfig.ReviewTask}.Key(memoryconfig.ReviewBudget)); bound > 0 {
		return int64(bound)
	}
	if window := a.window(ctx, settings, route); window > 0 {
		return int64(min(reviewCap, max(1, int(float64(window)*reviewShare))))
	}
	return reviewUnset
}

// The fork's last word once its rounds ran out: asked to sum up what it did without calling more tools, twice when the first answer is
// blank. The line said when it can't sum up
func (a *Agent) forkSummary(ctx context.Context, f *fork, call forkCall, messages []*sessionsv1.Message, offered []map[string]any,
	keep bool, limit int) string {
	messages = append(slices.Clone(messages), &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: summaryRequest})
	if !keep {
		offered = nil
	}
	for range 2 {
		reply, err := call(ctx, messages, offered)
		if err != nil {
			if ctx.Err() != nil {
				return ""
			}
			log.Warn().Str("session", f.session).Str("extension", f.extension).Err(err).Msg("A session fork could not sum up its work")
			return agentfailure.Site(agentfailure.NoSummary, agentfailure.Fields{Limit: limit})
		}
		if text := strings.TrimSpace(transport.StripReasoning(reply.GetText())); text != "" {
			return text
		}
	}
	return agentfailure.Site(agentfailure.NoSummary, agentfailure.Fields{Limit: limit})
}

// Tells the extension of a call its fork makes of a tool it may call, as the call starts: the tool and a copy of its arguments as a person is
// shown them, every secret in them masked and arguments that are no JSON object told as none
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

// Runs one call of the fork's model as the session's tools run it, under the time a call of the tool gets, the one tool a tool_call names
// called in its place: the compression marker check and the fork's guardrails run after the pre_tool_call hooks, the whole result is
// folded through the guardrails before any of it is saved aside, and outside content is fenced off as data. Its result, the images or
// videos it hands the model, and the data use limits of what it read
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
	broke, _ := tools.Broke(tool, text)
	reference, after := guard.fold(tool, run.Args, text, call.GetId(), broke || tools.Failed(text), len(run.Media) > 0)
	if reference != "" {
		text = reference
	} else {
		text = tools.Kept(def, run, text)
		guard.kept(call.GetId(), text)
	}
	text += after
	if def.Untrusted {
		var threats []string
		if text, threats = untrusted(def, text); len(threats) > 0 {
			a.prompts.Report(ctx, prompt.Found{Profile: env.Config.Profile(), Session: f.session, Source: prompt.SourceTool,
				From: "the result of " + def.Label() + " in a background run of the extension " + f.extension, Threats: threats, Did: prompt.DidFence})
		}
	}
	return text, run.Media, dataUse(nil, run.DataUse)
}

// One model call of a fork as the hooks of helper models hear it
type forkWatch struct {
	base    hooks.Auxiliary
	started time.Time
	route   provider.Route
}

// Fires pre_auxiliary_call for a model call of the fork, which reports as the extension's fork and never as a request of the session's turn.
// nil when no hook hears helper calls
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

// Fires post_auxiliary_call for a model call of the fork pre_auxiliary_call heard of: how long it took, and the reply or what failed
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
