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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/delegation"
	delegationconfig "github.com/nickheyer/icebath/v2/internal/delegation/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The agent's delegate_task tool: subagents run as sessions of their own through the agent's own turns
type delegates struct {
	*Agent
}

const (
	deliveryIndependent = "each ungrouped task / `group` returns on its own"
	deliveryJoined      = "one message per call"
	// Paragraph of how results come back for a session that waits for its subagents inside the call
	joinedDelivery = "Parallel children are joined and their results return in this tool call.\n\n"
	// Paragraph of how they come back to a session that hears of them later, with how the call's results are split into messages
	backgroundDelivery = "Sessions without a later-result consumer (including one-shot CLI and cron) join parallel children and return results in this " +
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
		"running subagents (whole tree), and each returns an 'interrupted' completion with partial output.\n\n" +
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
		Name:    "delegate_task",
		Toolset: "delegation",
		Title:   "Delegate",
		About:   "Hand parts of a task to subagents that work on them",
		Group:   "Subagents",
		Icon:    tools.IconAgent,
		Subject: "goal",
		Schema:  d.schema(nil),
		Dynamic: d.schema,
		Handler: d.delegate,
		// Subagents change files and the machine like the parent does
		Effect: tools.Mutates,
		// Subagents watch their own liveness, so no deadline of the agent cuts a call short
		Timeout: -1,
		// A spawn counts its subagents against the subagents a turn may start, and a control action counts none
		Counted: spawnCount,
		Search:  tools.Listed,
		// The results draw a card of every subagent's outcome, which reads the whole of them, so they are never cut
		Preview: tools.Preview{Whole: true},
		Summary: delegateLine,
	}}
}

// Line a pruned delegate_task result is kept as: a call with tasks runs them as a batch, which the line counts and names by its first goal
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

// Text on one line as Python's " ".join(text.splitlines()) puts it: each line break it knows a space, a carriage return and line feed one
// break, and a break that ends the text none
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

// spawnCount returns the subagents one delegate_task call starts, against tools.CapSubagents: one per task of a non-empty list, one for a
// call that names no list, such as a continue, and none for a control action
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

// Property of a schema: its type, then the keywords given, then its description
func param(kind, description string, extra map[string]any) map[string]any {
	out := map[string]any{"type": kind}
	maps.Copy(out, extra)
	out["description"] = description
	return out
}

// Whether the session waits for its subagents inside the call: a one-shot run, or a chat app session the settings keep inline
func joins(env *tools.Env) bool {
	if env == nil {
		return false
	}
	if env.OneShot {
		return true
	}
	return env.Config != nil && inlineChats(env.Config, env.Platform)
}

// Surfaces with no chat thread of a user's own
var nonMessaging = map[string]bool{"": true, "acp": true, "api_server": true, "cli": true, "codex": true, "gateway": true, "kanban": true, "local": true,
	"msgraph_webhook": true, "tool": true, "tui": true, "webhook": true, "oneshot": true, "subagent": true, "desktop": true}

// Whether a chat app session waits for the subagents of its own agent inside the turn: as the settings say, otherwise when the chat shows
// no messages of the agent while it works, which no chat app here does
func inlineChats(settings *config.Config, platform string) bool {
	if nonMessaging[strings.ToLower(strings.TrimSpace(platform))] {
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

// Schema of delegate_task for the session: its limits, its delivery, the backend's own task parameters and description, and the live
// controls left out where the session waits for its subagents inside the call. The limits of a subagent's session are those of the top of
// its spawn tree, which its own settings never raise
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
			"vision_analyze. Text files do NOT belong here, so put paths in 'context' instead.", map[string]any{"items": map[string]any{"type": "string"}}),
		"toolsets": param("array", "Optional toolsets this child may use, a subset of the ones your own tools belong to (e.g. a read-only research "+
			"child without the terminal). When omitted, the child may use all your toolsets. It can never get a tool you do not have.",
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
		"tasks": map[string]any{"type": "array", "minItems": 1, "items": map[string]any{"type": "object", "properties": item, "required": []string{"goal"}},
			"description": fmt.Sprintf("The tasks, up to %d in parallel for this user (set via delegation.max_concurrent_children). Each entry spawns one "+
				"subagent with isolated context and terminal session. A single task is a one-entry array. Required when spawning.", limit.children)},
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

// Result of a call the delegation policy declined before any subagent was started
func refusedResult(reason string) string {
	return tools.JSON(map[string]any{"error": reason, "refused": true})
}

func errorResult(message string) string {
	return tools.JSON(map[string]any{"error": message})
}

// One call of delegate_task being carried out: its tasks, where each runs, its subagents and how they are reported
type batch struct {
	a      *Agent
	parent *run
	call   *tools.Call
	cfg    *config.Config
	tasks  []*task
	// Subagent of each task, nil for one refused
	children   []*child
	refused    []*entry
	delegation string
	writers    []*transcript
	started    time.Time
	// Context and role of the call itself
	context, role string
	// Completion bucket of a background unit, and its id
	group   string
	grouped bool
	unit    string
	// Who started it when another than the agent did, such as the extension foo, and whether its result goes to them alone, the session
	// told nothing of it
	by    string
	quiet bool
	// The batch runs in the background as a unit the ledger keeps, set before its goroutine starts and never changed after: its cost goes
	// into its record, where whoever tells its session charges it
	background bool
	// The limits of the spawn tree the subagents of the call join, read from the settings of the session at its top
	limit treeLimit
	// The call goes to the background, where its subagents outlive the turn that made them. Each of them is then an execution of its own,
	// which the end of that turn leaves running, rather than one the turn reserves and ends with it
	detached bool
	// The route of the call was given by its caller rather than placed from its tasks, so a continue can't place its subagents again
	routed bool
	// The scheduler of automatic resumes started it, so it only runs in the background, and it reports on the route of the unit its
	// subagent stopped in, nil for another call
	auto     bool
	restored *authority.DelegationRoute
}

// Runs a delegate_task call: a control action on running children, or the subagents of its tasks spawned, in the call or in the background
func (d delegates) delegate(ctx context.Context, call *tools.Call) string {
	parent, err := d.run(call.SessionID)
	if err != nil {
		return errorResult("delegate_task requires a parent agent context.")
	}
	return d.Agent.delegateWith(ctx, parent, call, delegating{})
}

// How a call of delegate_task is carried out beyond what it asks: the route its tasks go on in place of the backend's when one is given,
// the effort and the speed its subagents run at over those of their route when given, such as those of the review task, in the background
// when forced even where the session's chat would join them. And for another than the agent, such as an extension, who started it and
// whether its result goes to them alone rather than into the session too. And for the scheduler of automatic resumes, whose continue takes
// over its own claim and only runs in the background, the unit row its subagent stopped in, whose route the continue reports on
type delegating struct {
	route         *delegation.Route
	effort, speed string
	background    bool
	by            string
	quiet         bool
	auto          bool
	restored      *authority.DelegationRoute
}

// Carries out a delegate_task call of the parent as how says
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

// depthRefusal is the refusal of a subagent below an agent that is depth levels down a spawn tree whose settings allow limit levels.
func depthRefusal(depth, limit int) string {
	return fmt.Sprintf("Delegation depth limit reached (depth=%d, max_spawn_depth=%d). Raise delegation.max_spawn_depth in config.yaml if "+
		"deeper nesting is required (no hard ceiling, but each level multiplies API cost).", depth, limit)
}

// prepared builds the batch for a delegate_task spawn, creating a subagent for each task and leaving out refused tasks.
// When the call is refused it returns nil and the call's result: spawning paused, the depth limit reached, unreadable tasks, toolsets
// without any tools, no task given, a one-shot run's budget spent, a subagent the store refused to reserve, or a subagent that could not
// be created. The depth and the subagents one call may start are those of the spawn tree, which the settings of the session at its top
// set, the depth counted as the store counts it.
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
		context: argText(args, "context"), role: topRole, by: how.by, quiet: how.quiet, limit: limit,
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
			// The call is refused whole: the subagents made for it end their executions and go with their sessions, which never ran, and a
			// one-shot run gets back what it was charged for them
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
			// A subagent the store refused is the delegation declining the call, as a limit of the settings is
			if refused, ok := errors.AsType[*refusedChild](err); ok {
				return nil, refusedResult(refused.reason)
			}
			return nil, errorResult(err.Error())
		}
		b.children[i] = c
	}
	return b, ""
}

// Subagents the settings let one call start, warned of once when set above ten
func (a *Agent) maxChildren(cfg *config.Config) int {
	n := maxChildren(cfg)
	if n > 10 && cfg.Stored(delegationconfig.MaxConcurrent) != nil {
		a.tree.mu.Lock()
		warned := a.tree.warned
		a.tree.warned = true
		a.tree.mu.Unlock()
		if !warned {
			log.Warn().Msgf("%d parallel subagents: each one uses model tokens on its own, so cost grows with the number.", n)
		}
	}
	return n
}

// Refusal once a one-shot session would start more subagents than delegation.oneshot_max_children lets it in all, the count charged
// otherwise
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

// Gives a one-shot run back what oneshotBudget charged it for a call whose subagents could not all be made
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

// Runs the subagents of a call to their ends, several at once up to the limit, and gives what they came to. A parent's stop, when it is
// honoured, takes the results of those still running as interrupted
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
		// The command and purpose a subagent handed a process over with are its text, masked as the rest of what it produced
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
	// A result the turn reads carries the data use limits of what its subagents read (upstream child_run.py)
	if !b.background {
		b.call.DataUse = dataUse(b.call.DataUse, b.use())
	}
	return out
}

// The data use limits of what the batch's subagents read
func (b *batch) use() []string {
	var ids []string
	for _, c := range b.children {
		if c != nil {
			ids = append(ids, c.session())
		}
	}
	return b.a.sessionsUse(ids...)
}

// What one call of delegate_task, or one background unit of it, came to
type combined struct {
	Results         []*entry `json:"results"`
	TotalDuration   float64  `json:"total_duration_seconds"`
	ProcessNotes    []string `json:"process_notes,omitempty"`
	LiveTranscripts []string `json:"live_transcripts,omitempty"`
	Group           *string  `json:"group,omitempty"`
	Note            string   `json:"note,omitempty"`
}

// Runs several subagents at once, at most the settings' limit at a time, the siblings that share the first one's prompt cache held until
// its reply begins (prefixGate). A parent's stop, when honoured, takes those not finished as interrupted. Each one's end is recorded on the
// background unit it belongs to, a failure told to the parent early while its siblings run, unless the subagent waits for an automatic
// resume, which reports on its own later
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
					done <- finished{c, failedEntry(c.index, "error", fmt.Sprint(p), 0)}
				}
			}()
			// The gate's wait comes before the slot, so no slot idles while a sibling waits for the leader's prompt cache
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
			if !honour && b.unit != "" && failedStatuses[f.e.Status] && !waitingOnResume(f.e) && len(pending) > 0 {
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

// What the results owe the parent before it reads them: summaries cut to its room with their whole text saved, and what the subagents cost
// added to its own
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
	// A background unit's cost goes into its record under the ledger's lock, with the mark that nothing more comes of the unit: the session
	// is charged by whoever tells it, as the ledger lets each part of the cost be taken once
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
	// A call in the turn charges the session whose turn it is, which this process runs
	if err := a.countSubagents(ctx, b.parent.sessionID(), total); err != nil {
		log.Warn().Str("session", b.parent.sessionID()).Err(err).Msg("Could not add the subagents' cost to the session")
	}
}

// Task the cost of subagents is kept under in the usage of the session that delegated to them: it counts in the totals of that session and
// lands in an attribution row of its own, which names no model and counts no call
const subagentTask = "subagent"

// Adds what subagents cost to the estimate of the session through the store's usage queue, as estimated where the session knows no better:
// the cost status becomes estimated while the session states none or an unknown one, and the cost source subagent while it states none. A
// stopped parent still pays, so nothing here ends with the caller's context. The record is read after the queue drained, so it holds what
// the session's own calls stated, and it names the source and profile the store makes a missing row with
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
		// The record can't be read, so the run of the session names where a row made for it belongs, and the stored cost status and source
		// stay as they are
		r.mu.Lock()
		delta.Source, delta.Profile = r.known.GetSource(), r.profile
		r.mu.Unlock()
	}
	return store.QueueUsage(ctx, session, delta)
}

// Fires subagent_stop for each subagent of the batch that finished: its session, role, summary with its secrets masked, status, the tool
// calls it made and how long it took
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
			Duration: int64(e.Duration * 1000), DataUse: dataUse(hooks.TurnOf(ctx).DataUse, a.sessionsUse(strs.Deref(session)))})
	}
}

// Window of the parent's model and the tokens its context holds now, zeros when not known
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

// Runs a control action on the children of the session's spawn tree, what it did told the user as the call's Display. The list shows the
// subagents that wait for an automatic resume after the running ones, and a stop of one of those cancels that resume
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
			call.Display = "Cancelled the automatic resume of subagent " + id
			return tools.JSON(map[string]any{"action": action, "subagent_id": id, "status": "dismissed", "note": "It will not resume automatically; " +
				"its worktree is no longer kept."})
		case authority.DismissRecorded:
			call.Display = "Recorded the stop of subagent " + id + " for its continue"
			return tools.JSON(map[string]any{"action": action, "subagent_id": id, "status": "stop_recorded", "note": "Your continue of it is " +
				"starting: if that continue is refused it ends stopped and never resumes automatically; if it starts, stop it again."})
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
			"completion message; once it has, action='continue' with this subagent_id gives it a follow-up.", id))
	}
	call.Display = "Told the subagent on “" + goal + "”: " + strs.Line(message)
	return tools.JSON(map[string]any{"action": action, "subagent_id": id, "status": "queued", "note": "Steering text queued. The subagent reads it " +
		"at its next step, right after its current model call or tool batch, and a long-running tool call is asked to move to the " +
		"background first. If the child finishes before that, the text is reported back as missed_steer in its completion entry."})
}

// The group of the tool that hands work to subagents, whose options are the area of subagents
func (d delegates) Groups() []tools.Group {
	return []tools.Group{{Title: "Subagents", Area: delegationconfig.Key, Order: 120}}
}
