package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/delegation"
	delegationconfig "github.com/lotekrelay/icebath/v2/internal/delegation/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// delegates provides the delegate_task tool for spawning and controlling isolated subagent sessions.
type delegates struct {
	*Agent
}

const (
	deliveryIndependent = "each ungrouped task / `group` returns on its own"
	deliveryJoined      = "one message per call"
	// Delivery description for sessions that join subagent results synchronously.
	joinedDelivery = "Parallel children are joined and their results return in this tool call.\n\n"
	// Delivery description for sessions that receive subagent results asynchronously.
	backgroundDelivery = "Sessions without a later-result consumer (including one-shot runs and cron) join parallel children and return results in this " +
		"tool call. Otherwise runs in the background: dispatch returns live transcript paths and results re-enter as a new message when subagents " +
		"finish (%s). Background results are delivered only BETWEEN your turns: finish whatever does not depend on them, then give a one-line " +
		"status and END YOUR TURN. Never wait or poll on transcripts, artifact files, or CI for a child. While children run, `action` " +
		"(list/steer/stop) controls them live.\n\n"
	descriptionHead = "Spawn isolated subagents for parallel or context-heavy work. Each gets its own conversation, terminal session, and toolset, and " +
		"only its final summary returns to you. Pass every task in `tasks`: one entry spawns one subagent, several run in parallel (limit in the tasks " +
		"description).\n\n"
	descriptionUses = "USE FOR: reasoning-heavy subtasks, work that would flood your context, or independent parallel workstreams.\n" +
		"DO NOT USE FOR (use these instead):\n" +
		"- Mechanical multi-step work with no reasoning needed -> execute_code\n" +
		"- A single tool call -> call the tool directly\n" +
		"- Tasks needing user interaction -> subagents cannot ask questions\n" +
		"- Durable work that must survive this session -> cronjob or terminal(background=True, notify=True, " +
		"persist_on_release=True). /stop, /new, or process exit halts " +
		"running subagents (entire tree), and each returns an 'interrupted' completion with partial output.\n\n" +
		"RULES:\n" +
		"- Children do not see this conversation: pass everything needed via 'context', including any required output language, tone, or style " +
		"(e.g. \"respond in Chinese\").\n" +
		"- Child summaries are SELF-REPORTS, not verified facts: a child claiming \"uploaded successfully\" or \"file written\" may be wrong. For " +
		"external side effects (uploads, remote writes, publishing), require a verifiable handle (URL, ID, absolute path) and verify it yourself before " +
		"telling the user the operation succeeded.\n" +
		"- Children cannot close tracked work: a child asked to close it returns findings instead, and the parent applies the transition.\n"
	descriptionTail = "- Children inherit the parent model unless pinned via delegation.provider / delegation.model in config.yaml."
)

func (d delegates) Tools() []tools.Def {
	return []tools.Def{{
		Name:     "delegate_task",
		Toolset:  "delegation",
		Title:    "Delegate",
		About:    "Delegate subtasks to isolated subagents",
		Group:    "Subagents",
		Icon:     tools.IconAgent,
		ViewKind: tools.ViewDelegation,
		Returns:  delegateReturns(),
		Subject:  "goal",
		Schema:   d.schema(nil),
		Dynamic:  d.schema,
		Fit:      fitDelegate,
		// The single-task shorthand at the top level, and a caller's max_iterations, which the handler reads and ignores in favor of
		// delegation.max_iterations.
		Accepts: []string{"goal", "context", "images", "max_iterations", "output_schema", "role"},
		Handler: d.delegate,
		// Subagents share the parent's filesystem and terminal side effects.
		Effect: tools.Mutates,
		// Subagents manage their own liveness timeouts without a global tool deadline.
		Timeout: -1,
		// Count spawned subagents toward the turn cap (control actions count as 0).
		Counted: spawnCount,
		Search:  tools.Listed,
		// Render full subagent outcome cards without truncation.
		Preview: tools.Preview{Whole: true},
		Summary: delegateLine,
	}}
}

// delegateLine formats a compact summary line for a pruned delegate_task result.
func delegateLine(args map[string]any, content string, length, _ int) string {
	tasks, _ := args["tasks"].([]any)
	from := args
	if len(tasks) > 0 {
		from, _ = tasks[0].(map[string]any)
	}
	goal := "'" + tools.SummaryClip(joinedLines(tools.SummaryText(from, "goal", "")), 60, 57) + "'"
	if len(tasks) > 0 {
		goal = strconv.Itoa(len(tasks)) + " tasks, first: " + goal
	}
	return "[delegate_task] " + goal + " (" + strs.Thousands(length) + " chars result)" + tools.SummaryFailure(content)
}

// joinedLines collapses line breaks into single spaces, stripping any trailing line break.
func joinedLines(text string) string {
	var out strings.Builder
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		switch r {
		case '\r', '\n', '\v', '\f', '\x1c', '\x1d', '\x1e', 0x85, 0x2028, 0x2029:
			if r == '\r' && strings.HasPrefix(text[i+size:], "\n") {
				size++
			}
			if i+size < len(text) {
				out.WriteByte(' ')
			}
		default:
			out.WriteString(text[i : i+size])
		}
		i += size
	}
	return out.String()
}

// spawnCount returns the subagent spawn count charged against tools.CapSubagents.
func spawnCount(args map[string]any) (string, int) {
	switch strings.ToLower(strings.TrimSpace(argText(args, "action"))) {
	case "list", "steer", "stop":
		return tools.CapSubagents, 0
	}
	if tasks, ok := args["tasks"].([]any); ok && len(tasks) > 0 {
		return tools.CapSubagents, len(tasks)
	}
	return tools.CapSubagents, 1
}

// param builds a JSON Schema property object.
func param(kind, description string, extra map[string]any) map[string]any {
	out := map[string]any{"type": kind}
	maps.Copy(out, extra)
	out["description"] = description
	return out
}

// joins reports whether the session waits synchronously for subagents inside the tool call.
func joins(env *tools.Env) bool {
	if env == nil {
		return false
	}
	if env.OneShot {
		return true
	}
	return env.Config != nil && inlineChats(env.Config, env.Platform)
}

// inlineChats reports whether a messaging platform session joins subagents inline according to config.
func inlineChats(settings *config.Config, platform string) bool {
	if surface.IsNonMessaging(platform) {
		return false
	}
	switch settings.GetString(delegationconfig.GatewayMode) {
	case delegationconfig.GatewayInline:
		return true
	case delegationconfig.GatewayBackground:
		return false
	}
	return false
}

// schema builds the delegate_task JSON schema for the current session using the root spawn-tree limits.
func (d delegates) schema(env *tools.Env) map[string]any {
	cfg := d.config
	if env != nil && env.Config != nil {
		cfg = env.Config
	}
	limit := treeLimit{children: maxChildren(cfg), depth: maxSpawnDepth(cfg)}
	if env != nil && env.Delegated != nil {
		if c := d.tree.find(env.Delegated.ID); c != nil {
			limit = d.limitOf(c.r)
		}
	}
	independent := cfg.GetBool(delegationconfig.IndependentCompletions)
	item := map[string]any{
		"goal": param("string", "What this subagent should accomplish. Be specific and self-contained. It knows nothing about your conversation history.", nil),
		"context": param("string", "Background THIS child needs: file paths, error messages, constraints. Each child sees only its own context, so "+
			"repeat shared background in every task that needs it.", nil),
		"output_schema": param("object", "Optional JSON Schema this child's final answer must validate against. It is told to the child up front, "+
			"and the parent validates with one bounded correction retry. The result gains schema_valid, plus schema_errors on failure, and the child's "+
			"raw text is still returned as summary, never discarded. Keep it forgiving: require only fields you will read.", nil),
		"images": param("array", "Optional images this child must SEE (max 8): local file paths or http(s) URLs (e.g. a screenshot the user sent, a "+
			"design mock, a chart). Vision-capable children receive the pixels on their first turn, and non-vision children get path hints for "+
			"vision_analyze. Text files do NOT belong here, so put paths in 'context' instead.",
			map[string]any{"items": map[string]any{"type": "string"}, "maxItems": maxTaskImages}),
		"toolsets": param("array", "Optional toolsets this child may use, a subset of the parent toolsets (e.g. a read-only research "+
			"child without the terminal). When omitted, the child may use all your toolsets. It can never receive a tool you do not have.",
			map[string]any{"items": map[string]any{"type": "string"}}),
	}
	if independent {
		item["group"] = param("string", "Optional result-delivery bucket within this call (only when delegation.independent_completions is enabled, "+
			"otherwise the whole call returns as one message). Tasks sharing a group return together in ONE message, and ungrouped tasks return "+
			"individually as each finishes. This does not order execution: if B needs A's output, dispatch B after A returns.", nil)
	}
	addendum := ""
	if backend, err := d.delegation.Active(cfg); err == nil {
		for _, p := range backend.Declared(cfg) {
			item[p.Name] = p.Schema
		}
		addendum = backend.Addendum(cfg)
	}
	properties := map[string]any{
		"tasks": map[string]any{"type": "array", "minItems": 1,
			"items": map[string]any{"type": "object", "properties": item, "required": []string{"goal"}},
			"description": fmt.Sprintf("The tasks, up to %d in parallel for this user (set via delegation.max_concurrent_children). Each entry spawns one "+
				"subagent with isolated context and terminal session. A single task is a one-entry array. Required when spawning.", limit.children)},
	}
	// The schema states the user's own task limit, so a model that follows it never sends a call that is cut down.
	if limit.children >= 1 {
		properties["tasks"].(map[string]any)["maxItems"] = limit.children
	}
	joined := joins(env)
	if !joined {
		properties["action"] = param("string", "Default 'spawn'. Live control of running children: 'list' = ids/goals/status/transcripts. 'steer' = "+
			"queue course-correction text into one child (subagent_id + message) without stopping it. 'stop' = end one child early (subagent_id, "+
			"partial result still returns). 'continue' = give a FINISHED child a follow-up (subagent_id + message): it resumes its own conversation "+
			"and returns like a spawn. Control actions return immediately, and goal/tasks are ignored unless spawning.",
			map[string]any{"enum": []string{"spawn", "list", "steer", "stop", "continue"}})
		properties["subagent_id"] = param("string", "Target for action='steer'/'stop'/'continue' (ids from the spawn response or action='list').", nil)
		properties["message"] = param("string", "For action='steer': the course correction, which the child reads at its next step mid-run. Be "+
			"directive and specific. For action='continue': the child's next instruction.", nil)
	}
	restrictions := "- Children cannot call delegate_task, clarify, memory, or cronjob.\n"
	if depth := limit.depth; depth >= 2 {
		restrictions = "- Children cannot call clarify, memory, or cronjob.\n" + fmt.Sprintf("- Children can themselves delegate while depth remains "+
			"(max_spawn_depth=%d). The runtime derives this from depth automatically.\n", depth)
	}
	delivery := deliveryJoined
	if independent {
		delivery = deliveryIndependent
	}
	description := descriptionHead + fmt.Sprintf(backgroundDelivery, delivery)
	if joined {
		description = descriptionHead + joinedDelivery
	}
	description += descriptionUses + restrictions + descriptionTail
	if addendum != "" {
		description += "\n" + addendum
	}
	return tools.Schema(description, []string{}, properties)
}

// refusedResult formats a policy refusal result before any subagent starts.
func refusedResult(reason string) string {
	return tools.JSON(map[string]any{"error": reason, "refused": true})
}

func errorResult(message string) string {
	return tools.JSON(map[string]any{"error": message})
}

// batch holds the resolved tasks, subagents, transcripts, and delivery state for a single delegate_task call.
type batch struct {
	a      *Agent
	parent *run
	call   *tools.Call
	cfg    *config.Config
	tasks  []*task
	// Child handles indexed by task (nil if refused).
	children   []*child
	refused    []*entry
	delegation string
	writers    []*transcript
	started    time.Time
	// Call-level context and role.
	context, role string
	// Background completion group and unit ID.
	group   string
	grouped bool
	unit    string
	// External initiator identifier and whether results bypass the parent session.
	by    string
	quiet bool
	// Chat sender from the delegating turn (zero when local). Subagent turns, notices, and results inherit this author.
	author tools.Author
	// True when running asynchronously as a ledger unit (set before launching the unit goroutine).
	background bool
	// Spawn-tree concurrency and depth limits inherited from the root session.
	limit treeLimit
	// True when subagents run in detached background executions that outlive the dispatching turn.
	detached bool
	// True when the caller supplied an explicit route rather than placing tasks dynamically.
	routed bool
	// True for auto-resume dispatches, along with the inherited delivery route.
	auto     bool
	restored *authority.DelegationRoute
}

// delegate dispatches a delegate_task tool call.
func (d delegates) delegate(ctx context.Context, call *tools.Call) string {
	parent, err := d.run(call.SessionID)
	if err != nil {
		return errorResult("delegate_task requires a parent agent context.")
	}
	return d.Agent.delegateWith(ctx, parent, call, delegating{})
}

// delegating configures custom routing, effort/speed overrides, background execution, or auto-resume state for delegateWith.
type delegating struct {
	route         *delegation.Route
	effort, speed string
	background    bool
	by            string
	quiet         bool
	auto          bool
	restored      *authority.DelegationRoute
}

// delegateWith executes a delegate_task call with the given options.
func (a *Agent) delegateWith(ctx context.Context, parent *run, call *tools.Call, how delegating) string {
	raw, _ := call.Args["action"].(string)
	switch action := strings.ToLower(strings.TrimSpace(raw)); action {
	case "list", "steer", "stop":
		return a.control(ctx, call, action)
	case "continue":
		return a.continueSubagent(ctx, parent, call, how)
	case "", "spawn":
	default:
		return errorResult(fmt.Sprintf("Unknown action '%s'. Use spawn (default), list, steer, stop, or continue.", raw))
	}
	b, refusal := a.prepared(ctx, parent, call, how)
	if b == nil {
		return refusal
	}
	if b.detached {
		return a.dispatch(ctx, b)
	}
	return tools.JSON(a.execute(ctx, b, true))
}

// depthRefusal formats the error returned when delegation exceeds max_spawn_depth.
func depthRefusal(depth, limit int) string {
	return fmt.Sprintf("Delegation depth limit reached (depth=%d, max_spawn_depth=%d). Raise delegation.max_spawn_depth in config.yaml if "+
		"deeper nesting is required (no hard ceiling, but each level multiplies API cost).", depth, limit)
}

// prepared validates parameters, resolves task placements and budgets, and spawns subagents for a delegate_task call.
func (a *Agent) prepared(ctx context.Context, parent *run, call *tools.Call, how delegating) (*batch, string) {
	route := how.route
	args := call.Args
	if a.tree.isPaused(parent) {
		return nil, refusedResult("Delegation spawning is paused. Clear the pause in /agents (`p`) or with `/agents resume` before retrying.")
	}
	cfg := call.Env.Config
	limit := a.limitOf(parent)
	if depth := parent.levels(); depth >= limit.depth {
		return nil, refusedResult(depthRefusal(depth, limit.depth))
	}
	topRole := normalizeRole(args["role"])
	if requested, ok := args["max_iterations"]; ok && requested != nil {
		log.Debug().Msgf("delegate_task: ignoring caller-supplied max_iterations=%v, using delegation.max_iterations=%d from config",
			requested, cfg.GetInt(delegationconfig.MaxIterations))
	}
	tasks, refusal := parseTasks(args, topRole, limit.children)
	if refusal == "" {
		refusal = a.knownToolsets(cfg, tasks)
	}
	if refusal != "" {
		return nil, errorResult(refusal)
	}
	var places []*placement
	if route != nil {
		p, err := a.resolveRoute(parent, cfg, *route, delegation.Default)
		if err != nil {
			return nil, errorResult(err.Error())
		}
		for range tasks {
			copied := *p
			places = append(places, &copied)
		}
	} else if places, refusal = a.place(parent, cfg, tasks); refusal != "" {
		return nil, refusedResult(refusal)
	}
	a.refuseWaiting(ctx, parent, cfg, tasks, places)
	for _, p := range places {
		if p.refusal == "" {
			a.tune(parent, p, how)
		}
	}
	b := &batch{a: a, parent: parent, call: call, cfg: cfg, tasks: tasks, children: make([]*child, len(tasks)), started: time.Now(),
		context: argText(args, "context"), role: topRole, by: how.by, quiet: how.quiet, author: call.Env.Author, limit: limit,
		detached: parent.child == nil && (how.background || !a.joinsCarried(parent, call.Env)), routed: route != nil}
	var reasons []string
	for i, p := range places {
		if p.refusal == "" {
			continue
		}
		b.refused = append(b.refused, &entry{TaskIndex: i, Status: "error", Error: p.refusal, Route: p.report})
		if !slices.Contains(reasons, p.refusal) {
			reasons = append(reasons, p.refusal)
		}
	}
	if len(b.refused) == len(tasks) {
		return nil, refusedResult(strings.Join(reasons, " "))
	}
	if refusal := a.oneshotBudget(parent, cfg, call.Env, len(tasks)-len(b.refused)); refusal != "" {
		return nil, refusedResult(refusal)
	}
	first := places[slices.IndexFunc(places, func(p *placement) bool { return p.refusal == "" })]
	model, providerName := first.model, first.provider
	b.delegation, b.writers = a.transcripts(ctx, cfg, tasks, model, providerName)
	for _, e := range b.refused {
		b.writers[e.TaskIndex].finalize(cfg, e)
	}
	updateManifest(cfg, b.delegation, b.refused, false)
	for i, t := range tasks {
		if places[i].refusal != "" {
			continue
		}
		c, err := a.spawn(ctx, b, t, places[i], b.writers[i])
		if err != nil {
			// Roll back all created children, sessions, and one-shot budget if any spawn fails.
			store, serr := a.store()
			for _, built := range b.children {
				if built == nil {
					continue
				}
				built.cleanup()
				if serr == nil {
					if _, err := store.Delete(context.WithoutCancel(ctx), built.session()); err != nil {
						log.Warn().Str("session", built.session()).Err(err).Msg("Could not remove the session for a subagent that never ran")
					}
				}
			}
			a.refundOneshot(parent, cfg, call.Env, len(tasks)-len(b.refused))
			// Surface store-level spawn refusals as delegation policy refusals.
			if refused, ok := errors.AsType[*refusedChild](err); ok {
				return nil, refusedResult(refused.reason)
			}
			return nil, errorResult(err.Error())
		}
		b.children[i] = c
	}
	return b, ""
}

// maxChildren returns the concurrent child limit and logs a one-time cost warning if configured above 10.
func (a *Agent) maxChildren(cfg *config.Config) int {
	n := maxChildren(cfg)
	if n > 10 && cfg.Stored(delegationconfig.MaxConcurrent) != nil {
		a.tree.mu.Lock()
		warned := a.tree.warned
		a.tree.warned = true
		a.tree.mu.Unlock()
		if !warned {
			log.Warn().Msgf("%d parallel subagents: each uses model tokens independently, so cost scales with count.", n)
		}
	}
	return n
}

// oneshotBudget checks and reserves against delegation.oneshot_max_children for one-shot runs.
func (a *Agent) oneshotBudget(parent *run, cfg *config.Config, env *tools.Env, requested int) string {
	if !env.OneShot {
		return ""
	}
	limit := cfg.GetInt(delegationconfig.OneshotMaxChildren)
	if limit == 0 {
		return ""
	}
	top := parent
	for top.child != nil {
		top = top.child.parent
	}
	top.mu.Lock()
	defer top.mu.Unlock()
	if top.spawned+requested > limit {
		return fmt.Sprintf("Delegation budget for this one-shot run is exhausted (%d/%d subagents used, delegation.oneshot_max_children). Do the "+
			"remaining work yourself in this session. Reviewing your own diff and running the tests inline is expected here, not a delegated review.",
			top.spawned, limit)
	}
	top.spawned += requested
	return ""
}

// refundOneshot restores reserved one-shot child budget after a failed spawn.
func (a *Agent) refundOneshot(parent *run, cfg *config.Config, env *tools.Env, charged int) {
	if !env.OneShot || cfg.GetInt(delegationconfig.OneshotMaxChildren) == 0 {
		return
	}
	top := parent
	for top.child != nil {
		top = top.child.parent
	}
	top.mu.Lock()
	top.spawned = max(top.spawned-charged, 0)
	top.mu.Unlock()
}

// execute runs all spawned children in the batch (respecting concurrency limits) and aggregates their results.
func (a *Agent) execute(ctx context.Context, b *batch, honour bool) *combined {
	var running []*child
	for _, c := range b.children {
		if c != nil {
			running = append(running, c)
		}
	}
	results := make([]*entry, 0, len(running))
	if len(running) == 1 {
		e := b.runChild(ctx, running[0])
		results = append(results, e)
		a.async.recordChild(b, e, honour)
	} else {
		results = a.parallel(ctx, b, running, honour)
	}
	slices.SortStableFunc(results, func(x, y *entry) int { return x.TaskIndex - y.TaskIndex })
	a.finalize(ctx, b, results)
	out := &combined{TotalDuration: seconds(time.Since(b.started))}
	for _, e := range results {
		if e.TaskIndex < len(b.writers) && b.writers[e.TaskIndex].path != "" {
			b.writers[e.TaskIndex].finalize(b.cfg, e)
			e.LiveTranscript = b.writers[e.TaskIndex].path
		}
	}
	results = append(results, b.refused...)
	slices.SortStableFunc(results, func(x, y *entry) int { return x.TaskIndex - y.TaskIndex })
	updateManifest(b.cfg, b.delegation, results, true)
	out.Results = results
	for _, e := range results {
		// Redact handoff command and note strings according to parent policy.
		for i := range e.HandedOff {
			e.HandedOff[i].Command, e.HandedOff[i].Note = childText(b.cfg, e.HandedOff[i].Command, false), childText(b.cfg, e.HandedOff[i].Note, false)
		}
		out.ProcessNotes = append(out.ProcessNotes, processLines(b.cfg, e)...)
	}
	for _, c := range running {
		if path := c.transcript.path; path != "" {
			out.LiveTranscripts = append(out.LiveTranscripts, path)
		}
	}
	if b.grouped {
		out.Group = &b.group
	}
	// Propagate child data-use classifications onto synchronous tool results.
	if !b.background {
		b.call.DataUse = dataUse(b.call.DataUse, b.use())
	}
	return out
}

// use returns the combined data-use classifications for all children in the batch.
func (b *batch) use() []string {
	var ids []string
	for _, c := range b.children {
		if c != nil {
			ids = append(ids, c.session())
		}
	}
	return b.a.sessionsUse(ids...)
}

// combined is the aggregated tool output for a synchronous call or background delegation unit.
type combined struct {
	Results         []*entry `json:"results"`
	TotalDuration   float64  `json:"total_duration_seconds"`
	ProcessNotes    []string `json:"process_notes,omitempty"`
	LiveTranscripts []string `json:"live_transcripts,omitempty" tools:"saved"`
	Group           *string  `json:"group,omitempty"`
	Note            string   `json:"note,omitempty"`
}

// parallel runs batch children concurrently behind a shared prompt-cache gate and concurrency semaphore.
func (a *Agent) parallel(ctx context.Context, b *batch, running []*child, honour bool) []*entry {
	slots := make(chan struct{}, b.limit.children)
	gate := newPrefixGate(a, b, running)
	type finished struct {
		c *child
		e *entry
	}
	done := make(chan finished, len(running))
	for _, c := range running {
		go func() {
			defer func() {
				if p := recover(); p != nil {
					done <- finished{c, failedEntry(c.index, "error", crashed("", "", "starting a subagent", p).Error(), 0)}
				}
			}()
			// Wait on the prefix gate before acquiring a concurrency slot so idle waiters do not block active slots.
			if !gate.hold(ctx, c, honour) {
				reason := "Stopped while waiting for the batch's shared prompt cache"
				e := failedEntry(c.index, "interrupted", reason, 0)
				e.role, e.Route = c.role, c.routeReport()
				e = c.finishFailed(e, c.closeSteering(), reason)
				c.releaseUnstarted()
				done <- finished{c, e}
				return
			}
			slots <- struct{}{}
			defer func() { <-slots }()
			done <- finished{c, b.runChild(ctx, c)}
		}()
	}
	pending := map[*child]bool{}
	for _, c := range running {
		pending[c] = true
	}
	var results []*entry
	stopped := ctx.Done()
	if !honour {
		stopped = nil
	}
	for len(pending) > 0 {
		select {
		case f := <-done:
			delete(pending, f.c)
			results = append(results, f.e)
			a.async.recordChild(b, f.e, honour)
			if !honour && b.unit != "" && slices.Contains(failedStatuses, f.e.Status) && !waitingOnResume(f.e) && len(pending) > 0 {
				a.async.taskFailed(b, f.e)
			}
		case <-stopped:
			for c := range pending {
				c.interrupt("parent agent interrupted")
			}
			deadline := time.After(abandonGrace)
			for len(pending) > 0 {
				select {
				case f := <-done:
					delete(pending, f.c)
					results = append(results, f.e)
				case <-deadline:
					for c := range pending {
						results = append(results, failedEntry(c.index, "interrupted", "Parent agent interrupted, and the child did not finish in time", 0))
						delete(pending, c)
					}
				}
			}
		}
	}
	return results
}

// finalize budgets child summaries, emits stop hooks, and records subagent costs.
func (a *Agent) finalize(ctx context.Context, b *batch, results []*entry) {
	free := 0
	if window, used := a.room(b.parent); window > 0 {
		free = window - used
		if free == 0 {
			free = -1
		}
	}
	a.budgetSummaries(b.cfg, b.call.Env, results, free)
	a.stopped(ctx, b, results)
	total := 0.0
	for _, e := range results {
		total += e.cost
	}
	// Record settled cost on the ledger unit so the delivering process charges the parent session once.
	if b.background {
		a.async.update(b.unit, func(kept *record) {
			kept.Cost += max(total, 0)
			kept.Settled = true
		})
		return
	}
	if total <= 0 {
		return
	}
	// Synchronous calls charge the parent session directly.
	if err := a.countSubagents(ctx, b.parent.sessionID(), total); err != nil {
		log.Warn().Str("session", b.parent.sessionID()).Err(err).Msg("Failed to record subagent cost on session")
	}
}

// subagentTask is the usage attribution task name for delegated subagent costs.
const subagentTask = "subagent"

// countSubagents queues estimated subagent cost onto the parent session using a non-cancellable context.
func (a *Agent) countSubagents(ctx context.Context, session string, total float64) error {
	store, err := a.store()
	if err != nil {
		return err
	}
	ctx = context.WithoutCancel(ctx)
	delta := sessions.UsageDelta{Estimated: total, Task: subagentTask}
	if read, err := store.Get(ctx, session); err == nil {
		delta.Source, delta.Profile = read.GetSource(), read.GetProfile()
		if status := read.GetUsage().GetCostStatus(); status == "" || status == "unknown" {
			delta.CostStatus = "estimated"
		}
		if source := read.GetUsage().GetCostSource(); source == "" || source == "none" {
			delta.CostSource = "subagent"
		}
	} else if r := a.here(session); r != nil {
		// Fall back to the active run's source and profile if the session record is unreadable.
		r.mu.Lock()
		delta.Source, delta.Profile = r.known.GetSource(), r.profile
		r.mu.Unlock()
	}
	return store.QueueUsage(ctx, session, delta)
}

// stopped fires the SubagentStop hook for each finished child in the batch.
func (a *Agent) stopped(ctx context.Context, b *batch, results []*entry) {
	if !a.hooks.Has(b.cfg, hooks.SubagentStop) {
		return
	}
	ctx = context.WithoutCancel(ctx)
	for _, e := range results {
		var session *string
		agent, goal := "", ""
		if e.TaskIndex >= 0 && e.TaskIndex < len(b.children) && b.children[e.TaskIndex] != nil {
			session = hooks.Optional(b.children[e.TaskIndex].session())
			agent = b.children[e.TaskIndex].id
		}
		if e.TaskIndex >= 0 && e.TaskIndex < len(b.tasks) {
			goal = b.tasks[e.TaskIndex].goal
		}
		var summary *string
		if e.Summary != nil {
			summary = hooks.Optional(cmp.Or(e.forced, childText(b.cfg, *e.Summary, true)))
		}
		steps := []hooks.Step{}
		for _, s := range e.ToolTrace {
			status := strings.ToLower(cmp.Or(s.Status, "unknown"))
			if status != "ok" && status != "error" {
				status = "unknown"
			}
			steps = append(steps, hooks.Step{Tool: cmp.Or(s.Tool, "unknown"), Input: map[string]any{"argument_keys": s.Input.Keys,
				"targets": s.Input.Targets}, In: s.ArgsBytes, Out: s.Result, Status: status})
		}
		a.hooks.Fire(ctx, b.cfg, hooks.SubagentStopped{Parent: hooks.Optional(b.parent.sessionID()), ParentTurn: hooks.TurnOf(ctx).ID,
			ChildSession: session, ChildAgent: agent, Role: hooks.Optional(e.role), Goal: goal, Summary: summary, Status: e.Status, Steps: steps,
			Duration: int64(e.Duration * 1000), Index: e.TaskIndex, Count: len(b.tasks), Delegation: b.delegation, Failure: e.FailureReason,
			DataUse: dataUse(hooks.TurnOf(ctx).DataUse, a.sessionsUse(strs.Deref(session)))})
	}
}

// room returns the parent model's context window and current token usage, or (0, 0) if unknown.
func (a *Agent) room(r *run) (int, int) {
	r.mu.Lock()
	prompt := int(r.spent.prompt)
	r.mu.Unlock()
	used, window, _, _ := a.dial(r)
	if used == 0 {
		used = prompt
	}
	if window <= 0 || used <= 0 {
		return 0, 0
	}
	return window, used
}

// control handles list, steer, and stop actions for live and auto-resuming subagents in the spawn tree.
func (a *Agent) control(ctx context.Context, call *tools.Call, action string) string {
	session, args := call.SessionID, call.Args
	lineage := a.ancestry(ctx, session)
	profile := a.config.Profile()
	if call.Env != nil && call.Env.Config != nil {
		profile = call.Env.Config.Profile()
	}
	if action == "list" {
		var entries []map[string]any
		var shown []string
		live := map[string]bool{}
		for _, c := range a.ownedBy(session, lineage) {
			listed := c.listed()
			var running time.Duration
			if s := listed.GetStarted(); s != nil && s.GetSeconds() > 0 && s.IsValid() {
				running = max(0, time.Since(s.AsTime()))
			}
			live[listed.GetId()] = true
			entries = append(entries, map[string]any{"subagent_id": listed.GetId(), "parent_id": strs.Nullable(listed.GetParentId()), "goal": listed.GetGoal(),
				"model": strs.Nullable(listed.GetModel()), "status": listed.GetStatus(), "running_seconds": seconds(running),
				"accepting_steer": listed.GetSteering(), "live_transcript": strs.Nullable(listed.GetTranscript())})
			shown = append(shown, strs.Line(listed.GetGoal())+" · "+listed.GetStatus()+" · "+strs.Rounded(running))
		}
		working, waiting := len(entries), 0
		for _, w := range a.waitingEntries(ctx, profile, session, lineage) {
			id, _ := w["subagent_id"].(string)
			if live[id] {
				continue
			}
			waiting++
			entries = append(entries, w)
			goal, _ := w["goal"].(string)
			note, _ := w["note"].(string)
			shown = append(shown, strs.Line(goal)+" · "+note)
		}
		if entries == nil {
			entries = []map[string]any{}
		}
		head := "No subagents are working"
		switch {
		case working > 0 && waiting > 0:
			head = strs.Count(working, "subagent") + " working, " + strconv.Itoa(waiting) + " waiting to resume"
		case working > 0:
			head = strs.Count(working, "subagent") + " working"
		case waiting > 0:
			head = strs.Count(waiting, "subagent") + " waiting to resume"
		}
		call.Display = strings.Join(append([]string{head}, shown...), "\n")
		payload := map[string]any{"action": "list", "count": len(entries), "subagents": entries}
		if len(entries) == 0 {
			payload["note"] = "No live subagents right now. Children that already finished have delivered (or will deliver) their results as normal " +
				"completion messages, so there is nothing to steer or stop."
		}
		return tools.JSON(payload)
	}
	id := strings.TrimSpace(argText(args, "subagent_id"))
	if id == "" {
		return errorResult(fmt.Sprintf("action='%s' requires subagent_id (from the spawn dispatch response or action='list').", action))
	}
	c := a.tree.find(id)
	if c == nil && action == "stop" {
		switch a.dismiss(ctx, profile, session, lineage, id) {
		case authority.Dismissed:
			call.Display = "Cancelled automatic resume for subagent " + id
			return tools.JSON(map[string]any{"action": action, "subagent_id": id, "status": "dismissed", "note": "It will not resume automatically, " +
				"and its worktree has been removed."})
		case authority.DismissRecorded:
			call.Display = "Recorded stop for subagent " + id + " before continue"
			return tools.JSON(map[string]any{"action": action, "subagent_id": id, "status": "stop_recorded", "note": "A continue is already " +
				"starting for this subagent. If refused, it will stay stopped without resuming automatically. If it starts, stop it again."})
		}
	}
	if c == nil || !a.owns(c, session, lineage) {
		return errorResult(fmt.Sprintf("No live subagent '%s' in this conversation's spawn tree. It may have already finished (its result arrives as a normal "+
			"completion message). Use action='list' to see live children.", id))
	}
	goal := strs.Line(c.listed().GetGoal())
	if action == "stop" {
		if !c.interrupt("The agent stopped subagent " + id + ".") {
			call.Display = "It had already finished: " + goal
			return errorResult(fmt.Sprintf("Could not interrupt '%s'. It likely finished in the last moment. Its result arrives as a normal completion "+
				"message.", id))
		}
		call.Display = "Stopping: " + goal
		return tools.JSON(map[string]any{"action": action, "subagent_id": id, "status": "interrupt_requested", "note": "The subagent stops at its next " +
			"iteration boundary (in-flight tool calls are asked to cancel). Its partial result still re-enters the conversation as a completion message, " +
			"so do not wait or poll."})
	}
	message := strings.TrimSpace(argText(args, "message"))
	if message == "" {
		return errorResult("action='steer' requires a non-empty 'message' describing the course correction.")
	}
	if !c.take(&steer{text: message, from: fromParent}) {
		call.Display = "It was already finishing: " + goal
		return errorResult(fmt.Sprintf("Subagent '%s' is no longer accepting steering (finishing or already finished). Its result arrives as a normal "+
			"completion message. Once it finishes, use action='continue' with this subagent_id for a follow-up.", id))
	}
	call.Display = "Sent steering to subagent on “" + goal + "”: " + strs.Line(message)
	return tools.JSON(map[string]any{"action": action, "subagent_id": id, "status": "queued", "note": "Steering text queued. The subagent reads it " +
		"at its next step, right after its current model call or tool batch, and a long-running tool call is asked to move to the " +
		"background first. If the child finishes before that, the text is reported back as missed_steer in its completion entry."})
}

// Groups returns tool group metadata for subagent settings. The delegation settings section has no command of its own, so the link
// opens it through /settings, which every client that can show the section runs.
func (d delegates) Groups() []tools.Group {
	return []tools.Group{{
		Title: "Subagents",
		Order: 120,
		Link: &tools.GroupLink{
			ConfigSection: delegationconfig.Key,
			Label:         "Subagents",
			Guidance:      "Manage subagent delegation in /settings " + delegationconfig.Key + ".",
			SlashCommand:  "settings " + delegationconfig.Key,
		},
	}}
}

// delegateReturns is the shape of a delegate_task result: the outcome of the tasks it ran (combined), a background delegation it
// dispatched, or what an action did to running subagents. It is the shape the DELEGATION result kind types.
func delegateReturns() map[string]any {
	shape := tools.Shape(combined{})
	properties, _ := shape["properties"].(map[string]any)
	texts := map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
	entries := map[string]any{"type": "array", "items": tools.Shape(entry{})}
	for name, field := range map[string]any{
		"action":        tools.Property("string", "Action the call took on running subagents: list, stop, steer or continue."),
		"subagent_id":   tools.Property("string", "Subagent the action names."),
		"status":        tools.Property("string", "Status of a dispatch or an action, such as dispatched, queued or interrupt_requested."),
		"note":          tools.Property("string", "What happens next."),
		"count":         tools.Property("integer", "Subagents listed, or tasks dispatched."),
		"mode":          tools.Property("string", "How a dispatch runs: background."),
		"delegation_id": tools.Property("string", "ID of the background delegation a dispatch started."),
		"goals":         texts,
		"units": map[string]any{"type": "array", "description": "Completion units a dispatch split into, each delivering on its own.",
			"items": tools.Returned("", []string{"delegation_id", "group", "task_indexes"}, map[string]any{
				"delegation_id": tools.Property("string", "ID of the unit."),
				"group":         map[string]any{"type": []any{"string", "null"}, "description": "Group name of the unit, or null."},
				"task_indexes": map[string]any{"type": "array", "items": map[string]any{"type": "integer"},
					"description": "Tasks of the unit."},
			})},
		"subagent_ids":          texts,
		"control_hint":          tools.Property("string", "How to list, steer or stop the subagents while they run."),
		"live_transcripts_hint": tools.Property("string", "What the files in live_transcripts hold."),
		"inline_results": map[string]any{"type": "array", "items": tools.Shape(entry{}),
			"description": "Outcome of the tasks of a unit the background pool did not take, run while the call waited."},
		"refused": map[string]any{"anyOf": []any{tools.Property("boolean", "True when delegation was refused before any subagent started."),
			map[string]any{"type": "array", "items": entries["items"], "description": "Tasks of a dispatch refused before they started."}}},
		"subagents": map[string]any{"type": "array", "description": "Subagents a list action found, working or waiting to resume.",
			"items": tools.Returned("", []string{"subagent_id", "goal", "status"}, map[string]any{
				"subagent_id":     tools.Property("string", "ID the stop, steer and continue actions take."),
				"parent_id":       map[string]any{"type": []any{"string", "null"}, "description": "Subagent that started it."},
				"goal":            tools.Property("string", "What it was asked to do."),
				"model":           map[string]any{"type": []any{"string", "null"}, "description": "Model it runs on."},
				"status":          tools.Property("string", "Its state."),
				"running_seconds": tools.Property("number", "Seconds it has been running."),
				"accepting_steer": tools.Property("boolean", "True when it takes steering now."),
				"live_transcript": map[string]any{"type": []any{"string", "null"}, "format": tools.SavedFormat,
					"description": "File its transcript is written to while it runs."},
				"note": tools.Property("string", "Words about a subagent waiting to resume."),
				"next_attempt_at": map[string]any{"type": []any{"number", "null"},
					"description": "When it next tries to resume, in seconds since 1970."},
				"auto_attempts": tools.Property("integer", "How many times it tried to resume."),
			})},
	} {
		properties[name] = field
	}
	shape["required"] = []string{}
	return shape
}
