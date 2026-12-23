package server

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	delegationconfig "github.com/lotekrelay/icebath/v2/internal/delegation/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentfailure "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	agentprompt "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	runs "github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/logx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Source label for subagent sessions.
	subagentSource = sessions.SourceSubagent
	// Heartbeat interval and consecutive idle cycle limits before marking a subagent stale.
	heartbeatEvery = 30 * time.Second
	staleIdle      = 15
	staleInTool    = 40
	// Grace period for a stale subagent to finish unwinding and deliver its result.
	staleGrace = 2 * time.Second
	// Liveness polling interval and idle threshold fraction for issuing a timeout warning.
	livenessPoll   = 5 * time.Second
	timeoutWarning = 0.8
	// Number of tool calls batched into a single subagent progress event.
	progressBatch = 5
	// Maximum image payload size (bytes) forwarded or downloaded for a subagent.
	maxChildImage = 20 << 20
)

// awake tracks elapsed active process time between polls, capping each step at step+1s so debugger pauses or host sleep do not trigger false timeouts.
type awake struct {
	step time.Duration
	last time.Time
}

func newAwake(step time.Duration) awake {
	return awake{step: step, last: time.Now()}
}

// look returns elapsed process time since the previous call, capped at step+1s.
func (w *awake) look(now time.Time) time.Duration {
	ran := min(max(now.Sub(w.last), 0), w.step+time.Second)
	w.last = now
	return ran
}

// blockedTools lists tools excluded from subagents (orchestrators retain delegate_task).
var blockedTools = []string{"delegate_task", "clarify", "memory", "send_message", "cronjob"}

// blockedToolsets lists toolsets excluded from subagents (orchestrators retain delegation).
var blockedToolsets = []string{"delegation", "kanban"}

// errDelegationEnded is the cancellation cause when the parent stops its delegation.
var errDelegationEnded = errors.New("parent delegation ended")

// child represents a spawned subagent session and its spawn-tree state.
type child struct {
	a *Agent
	// Subagent run and parent run.
	r      *run
	parent *run
	// Spawn-tree ID, parent subagent ID (empty for root children), and parent session ID.
	id, parentID, owner string
	// Depth below the root session (1 for direct children) and role (leaf or orchestrator).
	depth int
	role  string
	// Toolset allowlist inherited from the task (nil allows all permitted tools).
	toolsets []string
	// Resolved allowed tool names and whether parent MCP tools are inherited.
	keeps    map[string]bool
	keepsMCP bool
	// External initiator identifier if not started by the agent.
	by string
	// Delegation batch ID, task index/count, goal, route placement, images, output schema, and transcript writer.
	delegation   string
	index, count int
	goal         string
	place        *placement
	images       []string
	schema       any
	transcript   *transcript
	// Parent config used for delegation settings.
	cfg *config.Config
	// Parent surface platform and peer metadata exposed to subagent tools.
	platform string
	peer     *sessionsv1.Peer
	// Chat sender from the delegating parent turn (zero when local). Subagent turns and notices inherit this author.
	author tools.Author
	// Isolated git worktree, if enabled.
	tree *worktrees.Tree
	// Lease on the parent session's approval queue (nil for synchronous subagents).
	lease *approvals.Lease
	// Subagent session ID marked as owned by this task until released.
	marked string
	// Worker receipt stream for the subagent's writes (reserved on parent turn or standalone for background).
	stream *workers.Stream
	// Releases the provider credential slot held by this subagent.
	release func()
	// Auto-approve flag for dangerous commands and whether background process notices surface to the parent.
	approve, surface bool
	// Turn origin metadata inherited from the dispatching parent turn.
	origin *turnOrigin
	// System prompt addendum injected for this subagent.
	prompt string
	// Start timestamp and file paths previously read by the parent.
	started time.Time
	reads   []string
	// Durable auto-resume record (resumable.go), nil until start is persisted.
	durable *durable
	// Closed once the first reply streams or the run ends, unblocking prefix-cache siblings.
	first     chan struct{}
	firstOnce sync.Once
	// Closed when interruption is requested.
	stopped  chan struct{}
	stopOnce sync.Once

	mu sync.Mutex
	// Current lifecycle status: queued or running.
	status string
	model  string
	// Tool call counters, active tool name, and last activity timestamp/description.
	tools    int
	tool     string
	last     time.Time
	doing    string
	calls    int
	steering bool
	handed   []handed
	// Turn exit reason: completed or max_iterations.
	exit   string
	cancel context.CancelCauseFunc
	// Interruption cause that prevents queued or between-turn subagents from starting.
	stopping error
	// Pre-start auto-resume cancellation reason. If non-empty, execution is skipped.
	cancelled string
	// Buffered reasoning text and pending tool titles for the next progress batch.
	thought strings.Builder
	batch   []string
	// Idle duration that triggered stale abandonment (0 if not stale).
	staleAfter time.Duration
	// Completion channel for a timed-out turn still unwinding, or nil when none.
	unwinding <-chan error
	// Closed once letGo finishes releasing session resources.
	gone     chan struct{}
	goneOnce sync.Once
}

// delegatedSession holds persisted subagent metadata loaded from a session record.
type delegatedSession struct {
	transcript string
}

// delegatedOf extracts subagent metadata from a stored session, returning zero value for non-subagent sessions.
func delegatedOf(session *sessionsv1.Session) delegatedSession {
	if session.GetRelation() != sessions.RelationSubagent {
		return delegatedSession{}
	}
	return delegatedSession{transcript: session.GetTranscriptPath()}
}

// subagentFilter returns a session filter matching all stored subagent sessions.
func subagentFilter() *sessionsv1.Filter {
	return &sessionsv1.Filter{Relations: []string{sessions.RelationSubagent}, IncludeChildren: true, IncludeHidden: true, IncludeArchived: true,
		IncludeEmpty: true, IncludeOwned: true, IncludePinned: true}
}

// session returns the subagent's current session ID (updated across compressions).
func (c *child) session() string { return c.r.sessionID() }

// root walks up the spawn tree to return the top-level parent run.
func (c *child) root() *run {
	top := c.parent
	for range treeHops {
		if top.child == nil {
			break
		}
		top = top.child.parent
	}
	return top
}

// event constructs a Subagent watch event for the root session's watchers.
func (c *child) event(kind string) *agentv1.Subagent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return &agentv1.Subagent{Kind: kind, Id: c.id, ParentId: c.parentID, SessionId: c.session(), DelegationId: c.delegation, Depth: int32(c.depth - 1),
		TaskIndex: int32(c.index), TaskCount: int32(c.count), Goal: strings.TrimSpace(c.goal), Model: c.model, Role: c.role, ToolCount: int32(c.tools),
		Status: c.status, Started: timestamppb.New(c.started), Transcript: c.transcript.path}
}

// publish emits a Subagent watch event to the root session, merged into the fan-out of the root's reply first (spawntrees.go). A
// subagent that failed or ran out of time says so in words.
func (c *child) publish(event *agentv1.Subagent) {
	if event.GetKind() == "complete" {
		event.FailureWords = agentfailure.SubagentWords(event)
	}
	top := c.root()
	top.mu.Lock()
	defer top.mu.Unlock()
	c.a.fanned(top, event)
	top.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Subagent{Subagent: event}})
}

// touch updates the subagent's activity timestamp and optional description.
func (c *child) touch(doing string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.last = time.Now()
	if doing != "" {
		c.doing = doing
	}
}

// streamed records streamed output and reasoning tokens and unblocks the prefix gate.
func (c *child) streamed(text, reasoning string) {
	if c == nil {
		return
	}
	c.transcript.streamed(c.cfg, text)
	c.mu.Lock()
	c.thought.WriteString(reasoning)
	c.last = time.Now()
	c.mu.Unlock()
	c.began()
}

// began closes the first-reply channel to unblock siblings sharing the prompt cache.
func (c *child) began() {
	c.firstOnce.Do(func() {
		if c.first != nil {
			close(c.first)
		}
	})
}

// answered increments the model call count and emits any accumulated reasoning.
func (c *child) answered() {
	if c == nil {
		return
	}
	c.began()
	c.mu.Lock()
	c.calls++
	c.last = time.Now()
	thought := strings.TrimSpace(c.thought.String())
	c.thought.Reset()
	c.mu.Unlock()
	if thought == "" {
		return
	}
	c.transcript.thinking(c.cfg, thought)
	event := c.event("thinking")
	event.Text = thought
	c.publish(event)
}

// toolStarted records a tool invocation, publishes progress events, and fires SubagentProgress hooks.
func (c *child) toolStarted(name, args string) {
	if c == nil {
		return
	}
	def, known := c.a.tools.Def(name)
	title := name
	if known {
		title = def.Label()
	}
	c.mu.Lock()
	c.tools++
	c.tool, c.last, c.doing = title, time.Now(), "running "+title
	c.batch = append(c.batch, title)
	var batched []string
	if len(c.batch) >= progressBatch {
		batched, c.batch = c.batch, nil
	}
	calls := c.tools
	c.mu.Unlock()
	shown := args
	if known {
		shown = def.ShownArguments(c.cfg, args)
	}
	c.transcript.toolStart(c.cfg, name, shown)
	event := c.event("tool")
	event.Tool, event.Preview = title, def.SubjectOf(shown)
	c.publish(event)
	// Fires SubagentProgress hooks asynchronously so they do not block subagent execution.
	if c.a.hooks.Has(c.cfg, hooks.SubagentProgress) {
		progressed := hooks.SubagentProgressed{Parent: hooks.Optional(c.parent.sessionID()), ChildSession: hooks.Optional(c.session()),
			ChildAgent: c.id, Tool: title, Subject: event.Preview, Calls: calls}
		c.a.aside(func() {
			progressed.DataUse = c.a.sessionsUse(c.session())
			c.a.hooks.Fire(c.a.ctx, c.cfg, progressed)
		})
	}
	if len(batched) > 0 {
		c.progress(batched)
	}
}

// progress formats and publishes a batched summary of recent tool calls.
func (c *child) progress(titles []string) {
	counts := map[string]int{}
	var names []string
	for _, title := range titles {
		if counts[title]++; counts[title] == 1 {
			names = append(names, title)
		}
	}
	for i, name := range names {
		if counts[name] > 1 {
			names[i] = fmt.Sprintf("%s (%d)", name, counts[name])
		}
	}
	tag := c.a.tree.tag(c.owner, c.delegation)
	prefix := ""
	switch {
	case c.count > 1 && tag != "":
		prefix = fmt.Sprintf("[%s · %d/%d] ", tag, c.index+1, c.count)
	case c.count > 1:
		prefix = fmt.Sprintf("[%d/%d] ", c.index+1, c.count)
	case tag != "":
		prefix = "[" + tag + "] "
	}
	event := c.event("progress")
	event.Text = prefix + "Ran " + strs.And(names)
	c.publish(event)
}

// toolFinished clears the active tool state and logs the result to the transcript.
func (c *child) toolFinished(name, result string, failed bool, took time.Duration) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.tool, c.last = "", time.Now()
	c.mu.Unlock()
	c.transcript.toolResult(c.cfg, name, result, took, failed)
	c.checkpoint()
}

// interrupt cancels the subagent's active turn or prevents queued execution, preserving the first reason.
func (c *child) interrupt(reason string) bool {
	stop := errors.New(reason)
	c.mu.Lock()
	if c.stopping == nil {
		c.stopping = stop
	}
	cancel := c.cancel
	c.mu.Unlock()
	c.stopOnce.Do(func() {
		if c.stopped != nil {
			close(c.stopped)
		}
	})
	if cancel != nil {
		cancel(stop)
		return true
	}
	return c.a.tree.find(c.id) == c
}

// stopAsked returns the interruption cause, or nil if not interrupted.
func (c *child) stopAsked() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stopping
}

// fingerprint captures subagent progress state for stale and idle timeout detection.
type fingerprint struct {
	calls int
	tool  string
	last  time.Time
}

func (c *child) fingerprint() fingerprint {
	c.mu.Lock()
	defer c.mu.Unlock()
	return fingerprint{c.calls, c.tool, c.last}
}

// delegated returns the tool context handle exposed to the subagent's tools.
func (c *child) delegated() *tools.Delegated {
	return &tools.Delegated{Parent: c.owner, ID: c.id, Delegation: c.delegation, Depth: c.depth, Goal: c.goal,
		Handoffs: func() int {
			c.mu.Lock()
			defer c.mu.Unlock()
			return len(c.handed)
		},
		Handoff: func(process, command, note string) {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.handed = append(c.handed, handed{Process: process, Command: command, Note: note})
		},
		Notify: func(notice tools.Notice) error { return c.a.deliver(c.parent, notice, c.author) },
	}
}

// notice forwards a child background process notice to the parent if surfacing is enabled.
func (c *child) notice(notice tools.Notice) error {
	if c.surface {
		return c.a.deliver(c.parent, notice, c.author)
	}
	log.Debug().Str("subagent", c.id).Str("title", notice.Title).
		Msg("Suppressed subagent-owned process notification (delegation.surface_child_process_notifications=false)")
	return nil
}

// asks routes approval prompts to the root session's policy or parent lease, falling back to configured auto-decision.
func (c *child) asks(asking *approvals.Context) {
	top := c.root()
	asking.Session, asking.Source, asking.Finite, asking.Launched = top.sessionID(), c.platform, top.finite.Load(), top.launched.Load()
	// A subagent of an unattended single query has its prompts approved as the query's own are (finite.go).
	asking.Config = top.unattending(asking.Config)
	asking.Started, asking.Asker = c.origin.now()
	asking.Viewer, asking.Viewing = false, nil
	if !c.approve && c.lease != nil {
		asking.Session, asking.Lease = c.owner, c.lease
		return
	}
	asking.Answer = c.answer
}

// answer auto-approves or auto-denies dangerous commands based on delegation settings.
func (c *child) answer(command, description string) string {
	if c.approve {
		log.Warn().Msgf("Subagent auto-approved dangerous command: %s (%s)", command, description)
		return "once"
	}
	log.Warn().Msgf("Subagent auto-denied dangerous command: %s (%s). Turn on Risky under Subagents in /settings to allow.", command,
		description)
	return "deny"
}

// offers reports whether a tool definition is permitted for this subagent.
func (c *child) offers(def tools.Def) bool {
	if c.keeps != nil && !c.keeps[def.Name] && !(c.keepsMCP && def.MCP != "") {
		return false
	}
	orchestrates := c.role == "orchestrator"
	if slices.Contains(blockedTools, def.Name) && !(orchestrates && def.Name == "delegate_task") {
		return false
	}
	return !slices.Contains(blockedToolsets, def.Toolset) || orchestrates && def.Toolset == "delegation" && def.Name == "delegate_task"
}

// workspace returns the parent's current terminal working directory, falling back to directory.
func (a *Agent) workspace(parent *run, settings *config.Config, directory string) string {
	if a.terminal != nil {
		if folder := a.terminal.Folder(settings, parent.sessionID()); folder != "" && fsx.IsDir(folder) {
			return folder
		}
	}
	if abs, err := filepath.Abs(fsx.ExpandHome(directory)); err == nil {
		return abs
	}
	return directory
}

const (
	childIntro            = "You are a focused subagent working on a specific delegated task."
	childContextFilesHead = "\nThe workspace's project context files are reproduced below. Their conventions and invariants are binding for your work in " +
		"this workspace.\n\n"
	childCompletion = "\nComplete this task using the tools available to you. When finished, provide a clear, concise summary of:\n" +
		"- What you did\n- What you found or accomplished\n- Any files you created or modified\n- Any issues encountered\n\n" +
		"Important workspace rule: Never assume a repository lives at /workspace/... or any other container-style path unless the task/context " +
		"explicitly gives that path. If no exact local path is provided, discover it first before issuing git/workdir-specific commands.\n\n" +
		"Keep your final summary tight: lead with outcomes, prefer bullet points over paragraphs, and don't replay your whole process. Your response " +
		"is returned to the parent agent as a summary, and overlong summaries crowd out the parent's context window."
	childOrchestrator = "\n## Subagent Spawning (Orchestrator Role)\n" +
		"You have access to the `delegate_task` tool and CAN spawn your own subagents to parallelize independent work.\n\n" +
		"WHEN to delegate:\n" +
		"- The goal decomposes into 2+ independent subtasks that can run in parallel (e.g. research A and B simultaneously).\n" +
		"- A subtask is reasoning-heavy and would flood your context with intermediate data.\n\n" +
		"WHEN NOT to delegate:\n" +
		"- Single-step mechanical work. Do it directly.\n" +
		"- Trivial tasks you can execute in one or two tool calls.\n" +
		"- Re-delegating your entire assigned goal to one worker (that's just pass-through with no value added).\n\n" +
		"Coordinate your workers' results and synthesize them before reporting back to your parent. You are responsible for the final summary, not " +
		"your workers.\n\n"
	childLeafNote = "Your own children MUST be leaves (cannot delegate further) because they will reach the maximum nesting depth. The system manages " +
		"this automatically, and no parameter override is available."
	childNestedNote = "Your own children can themselves delegate because depth remains. The system determines this automatically from the nesting " +
		"depth, and children at the maximum depth cannot delegate further. No parameter override is available."
)

// childPrompt assembles the system prompt addendum including context, workspace path, project rules, and orchestrator notes.
func (a *Agent) childPrompt(ctx context.Context, settings *config.Config, brief, workspace, role string, maxDepth, depth int, files bool) string {
	parts := []string{childIntro}
	if strings.TrimSpace(brief) != "" {
		parts = append(parts, "\nCONTEXT:\n"+brief)
	}
	if strings.TrimSpace(workspace) != "" {
		parts = append(parts, "\nWORKSPACE PATH:\n"+workspace+"\nUse this exact path for local repository/workdir operations unless the task explicitly "+
			"says otherwise.")
		if files {
			if loaded := strings.TrimSpace(agentprompt.ContextFiles(ctx, &prompt.Env{Config: settings, Cwd: workspace}, a.tools)); loaded != "" {
				parts = append(parts, childContextFilesHead+loaded)
			}
		}
	}
	parts = append(parts, childCompletion)
	if role == "orchestrator" {
		note := childNestedNote
		if depth+1 >= maxDepth {
			note = childLeafNote
		}
		parts = append(parts, childOrchestrator+fmt.Sprintf("NOTE: You are at depth %d. The delegation tree is capped at max_spawn_depth=%d. ", depth,
			maxDepth)+note)
	}
	return strings.Join(parts, "\n")
}

// compressionCap returns the effective compression token threshold for subagents, capped by profile settings.
func compressionCap(settings *config.Config) int {
	n := settings.GetInt(delegationconfig.CompressionThreshold)
	if n == 0 {
		return 0
	}
	if existing := settings.GetInt(contextsconfig.ThresholdTokens); existing > 0 {
		return min(n, existing)
	}
	return n
}

// spawn creates the subagent session, worker execution, routing, prompt, and tree entry for a task.
func (a *Agent) spawn(ctx context.Context, b *batch, t *task, p *placement, writer *transcript) (*child, error) {
	parent := b.parent
	// Child depth is one greater than parent depth, matching execution reservation depth.
	depth, parentID := parent.levels()+1, ""
	if pc := parent.child; pc != nil {
		parentID = pc.id
	}
	maxDepth := b.limit.depth
	role := "leaf"
	if depth < maxDepth {
		role = "orchestrator"
	}
	id := fmt.Sprintf("sa-%d-%s", t.index, strs.Random(4))
	c := &child{a: a, parent: parent, id: id, parentID: parentID, owner: parent.sessionID(), depth: depth, role: role, toolsets: t.toolsets,
		by: b.by, delegation: b.delegation, index: t.index, count: len(b.tasks), goal: t.goal, place: p, images: t.images, schema: t.schema,
		transcript: writer, cfg: b.cfg,
		platform: b.call.Env.Platform, peer: b.call.Env.Peer, author: b.author,
		approve: b.cfg.GetBool(delegationconfig.SubagentAutoApprove),
		surface: b.cfg.GetBool(delegationconfig.SurfaceChildProcessNotifications), status: "queued", steering: true, release: func() {},
		first: make(chan struct{}), stopped: make(chan struct{})}
	c.origin = originOf(ctx, parent)
	if len(t.toolsets) > 0 {
		found, _ := a.tools.Resolve(b.cfg, t.toolsets)
		c.keeps, c.keepsMCP = make(map[string]bool, len(found)), b.cfg.GetBool(delegationconfig.InheritMCPToolsets)
		for name := range found {
			c.keeps[name] = true
		}
	}
	workspace := a.workspace(parent, b.cfg, b.call.Env.Cwd)
	directory := workspace
	if b.cfg.GetBool(delegationconfig.WorktreeIsolation) && a.worktrees != nil {
		if backend, err := a.terminal.Configured(b.cfg); err != nil || backend.Name != "local" {
			log.Debug().Msg("worktree isolation skipped: non-local terminal backend")
		} else if c.tree = a.worktrees.SubagentFor(ctx, b.cfg, workspace, id); c.tree != nil {
			directory = c.tree.Path
			c.goal += c.tree.SubagentNote()
		}
	}
	// Clean up worktree, tree tracking, execution, and session on spawn failure.
	var made string
	var stream *workers.Stream
	undo := func() {
		if c.tree != nil {
			a.worktrees.FinishSubagent(b.cfg, *c.tree)
			c.tree = nil
		}
		if made == "" {
			return
		}
		a.subagentOf(made, false)
		a.discard(context.WithoutCancel(ctx), made, stream)
	}
	brief := t.context
	if t.schema != nil {
		brief = withContract(brief, t.schema)
	}
	values := map[string]any{agentconfig.MaxTurns: b.cfg.GetInt(delegationconfig.MaxIterations)}
	if !p.viaProfile {
		// Omit SOUL.md, skills, and memory while inheriting parent instruction-file rules.
		values[agentconfig.IgnoreRules] = true
		values[agentconfig.SubdirectoryHints] = b.cfg.GetBool(agentconfig.SubdirectoryHints) && !b.cfg.GetBool(agentconfig.IgnoreRules)
	} else {
		// Delegated calls bypass IgnoreRules in hints.go, so inspect the target profile's own setting.
		own := a.config.In(p.profile)
		values[agentconfig.SubdirectoryHints] = own.GetBool(agentconfig.SubdirectoryHints) && !own.GetBool(agentconfig.IgnoreRules)
	}
	if limit := compressionCap(b.cfg); limit > 0 {
		values[contextsconfig.ThresholdTokens] = limit
	}
	if p.fallbacks != nil {
		values[agentconfig.Fallbacks] = p.fallbacks
	} else if p.pinned && !p.viaProfile {
		values[agentconfig.Fallbacks] = []string{}
	}
	name, model, effort := p.provider, p.model, p.effort
	if !p.viaProfile && p.fixed == nil {
		// Inherits the parent's base route and session settings without transient failover or mixture state.
		own, _ := a.sessionValues(a.ownSettings(parent))
		// Subagent replies never use mixture routing.
		own[agentconfig.MixtureActive] = ""
		for key, value := range own {
			if _, set := values[key]; !set {
				values[key] = value
			}
		}
		if name == "" {
			instance, route, err := a.parentRoute(parent, p)
			if err != nil {
				undo()
				return nil, err
			}
			name, model = instance.ID, cmp.Or(model, route.Model)
		}
		if effort == "" {
			effort = a.inheritedEffort(parent, model)
		}
		values[agentconfig.Provider] = name
		if model != "" {
			values[agentconfig.Model] = model
		}
		if effort != "" {
			values[agentconfig.ReasoningEffort] = effort
		}
	}
	if p.fixed != nil {
		if effort == "" {
			effort = a.inheritedEffort(parent, cmp.Or(model, p.fixed.Model))
		}
		// Fixed backends manage provider selection directly without a profile provider.
		values[agentconfig.Provider] = ""
	}
	// Mark overrides as fixed unless routed via a profile that resolves settings dynamically.
	overrides := sessions.Overrides{Base: values, Fixed: !p.viaProfile}
	settings := a.config.In(p.profile).With(overrides.Layer())
	// Inherits the parent's active provider account seat when using the same profile.
	account := ""
	if name != "" && p.profile == parent.profileName() {
		account = parent.seat.AccountOn(name)
	}
	kept := map[string]any{sessions.OverridesKey: overrides}
	if name != "" && account != "" {
		kept[seatsKey] = map[string]string{name: account}
	}
	recorded, err := json.Marshal(kept)
	if err != nil {
		undo()
		return nil, err
	}
	// Builds the durable ownership claim with process identity and tree limits.
	pid, birth := a.identity()
	claim := workers.ChildClaim{Profile: p.profile, PID: pid, Birth: birth, Principal: authority.PrincipalSubagent.With(parent.sessionID()),
		Subagent: id, Transcript: writer.path, Directory: directory, Provider: name, Account: account, Children: b.limit.children,
		Depth: b.limit.depth}
	if made, stream, err = a.childExecution(ctx, b, claim, model, kept, string(recorded)); err != nil {
		undo()
		return nil, err
	}
	c.stream = stream
	// Marks the session before creating its run so idle eviction cannot reclaim it.
	c.marked = made
	a.subagentOf(c.marked, true)
	r, err := a.run(made)
	if err != nil {
		undo()
		return nil, err
	}
	// Inherit parent viewer hold and assign a sibling cache scope isolated from the parent.
	holder := parent.heldBy()
	scope := transport.Sibling(a.cacheScope(ctx, parent))
	r.mu.Lock()
	r.child, r.client, r.provider, r.model, r.effort, r.holder = c, parent.shell(), name, model, effort, holder
	if scope != "" {
		r.scoped = scoping{session: made, scope: scope}
	}
	r.mu.Unlock()
	c.r = r
	// Notify runtime watchers about the new active subagent.
	a.stir()
	c.model = cmp.Or(model, p.fixedModel(parent, a))
	if a.terminal != nil {
		a.terminal.Alias(settings, made, parent.sessionID(), directory)
	}
	// Subagents dynamically inherit their parent session's approval mode, including mid-run changes.
	a.approvals.Inherit(made, parent.sessionID())
	// Match parent project context-file loading policy.
	c.prompt = a.childPrompt(ctx, settings, brief, workspace, role, maxDepth, depth, !p.viaProfile && !b.cfg.GetBool(agentconfig.IgnoreRules))
	a.tree.add(c)
	// Forward any unread steering messages queued on the parent turn.
	c.inherit()
	c.publish(c.event("spawn_requested"))
	a.hooks.Fire(context.WithoutCancel(ctx), b.cfg, hooks.SubagentStarted{Parent: hooks.Optional(parent.sessionID()), ParentTurn: hooks.TurnOf(ctx).ID,
		ParentAgent: hooks.Optional(parentID), ChildSession: hooks.Optional(made), ChildAgent: id, Role: role, Goal: t.goal,
		Index: c.index, Count: c.count, Delegation: c.delegation, DataUse: hooks.TurnOf(ctx).DataUse})
	return c, nil
}

// childClosing is the store refusal code returned when the parent session is draining.
const childClosing = "runtime_draining"

// closingChild is the model-facing message returned when a closing session rejects a subagent.
const closingChild = "This session is closing (exit, /clear, /new, or handoff), so it cannot start new subagents."

// unitSeparator separates the parent execution ID from the unit ID in background subagent execution IDs.
const unitSeparator = "/unit:"

// refusedChild represents a store-level or draining refusal treated as a delegation policy refusal.
type refusedChild struct {
	reason string
}

func (e *refusedChild) Error() string { return e.reason }

// childRefusal maps store reservation refusal codes to model-facing error messages.
func childRefusal(code string, depth int, claim workers.ChildClaim) string {
	switch code {
	case workers.RefusedDepth:
		return depthRefusal(depth, claim.Depth)
	case workers.RefusedCapacity:
		return fmt.Sprintf("The parent agent already runs %s, which is the delegation.max_concurrent_children limit. Wait until "+
			"one finishes before delegating more, or raise delegation.max_concurrent_children in config.yaml.", strs.Count(claim.Children, "subagent"))
	case childClosing:
		return closingChild
	}
	return fmt.Sprintf("The session store refused to start the subagent (%s).", code)
}

// closingFor reports whether the agent is shutting down or no longer holds run r.
func (a *Agent) closingFor(r *run) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ctx.Err() != nil || !a.runsHere(r)
}

// childExecution creates the subagent session and execution stream (reserved on parent turn for sync, or standalone for background).
func (a *Agent) childExecution(ctx context.Context, b *batch, claim workers.ChildClaim, model string, kept map[string]any,
	recorded string) (string, *workers.Stream, error) {
	ctx = context.WithoutCancel(ctx)
	store, err := a.store()
	if err != nil {
		return "", nil, err
	}
	closing := a.closingFor(b.parent)
	under := b.parent.receipts()
	if under != nil && !b.detached {
		// Always record the reservation as a stream receipt, including draining refusals.
		if closing {
			claim.Refused = childClosing
		}
		return a.reserveChild(ctx, store, under, claim, model, kept)
	}
	if closing {
		return "", nil, &refusedChild{reason: closingChild}
	}
	root := b.parent.sessionID()
	if under != nil {
		root = under.At().Execution
	}
	return a.registerChild(ctx, store, root, cmp.Or(b.delegation, claim.Subagent), b.parent.sessionID(), claim, model, recorded)
}

// reserveChild reserves a child execution on the parent's turn stream, opens its stream, and creates the subagent session.
func (a *Agent) reserveChild(ctx context.Context, store sessions.Store, under *workers.Stream, claim workers.ChildClaim, model string,
	config map[string]any) (string, *workers.Stream, error) {
	secret := workers.NewSecret()
	at := under.At()
	reserved, err := under.ReserveChild(ctx, secret, claim)
	if err != nil {
		return "", nil, err
	}
	if reserved.Refused != "" {
		return "", nil, &refusedChild{reason: childRefusal(reserved.Refused, workers.Depth(under.At().Execution), claim)}
	}
	made := *reserved.Child
	proof, err := claim.Scope(made, secret).Claim(claim.Principal)
	var stream *workers.Stream
	if err == nil {
		stream, err = workers.NewStream(ctx, store.Workers(), workers.Opening{Execution: made.Execution, Session: made.Session,
			Generation: made.Generation, Proof: proof, Process: a.processKey()})
	}
	if err != nil {
		log.Warn().Str("session", made.Session).Str("execution", made.Execution).Err(err).
			Msg("Failed to open stream for reserved subagent, ending execution")
		a.endUnopened(ctx, store, workers.Ident{Epoch: at.Epoch, Execution: made.Execution, Session: made.Session,
			Generation: made.Generation, Sequence: 1})
		return "", nil, err
	}
	create := workers.Create{Source: sessions.SourceSubagent, Config: config}
	if model != "" {
		create.Model = &model
	}
	return a.created(ctx, made.Session, stream, create)
}

// registerChild creates a standalone child session and execution outside the parent turn's reservations so it outlives the turn.
func (a *Agent) registerChild(ctx context.Context, store sessions.Store, root, unit, parent string, claim workers.ChildClaim, model,
	recorded string) (string, *workers.Stream, error) {
	created, err := store.Create(ctx, &sessionsv1.Session{Profile: claim.Profile, Source: sessions.SourceSubagent, ParentId: parent,
		Relation: sessions.RelationSubagent, SubagentId: claim.Subagent, TranscriptPath: claim.Transcript, Directory: claim.Directory,
		Model: model, ModelConfig: recorded, Provider: claim.Provider, Account: claim.Account})
	if err != nil {
		return "", nil, err
	}
	session, generation := created.GetId(), authority.Generation(created.GetRuntimeGeneration())
	execution, secret := workers.ChildExecution(root+unitSeparator+unit), workers.NewSecret()
	record, err := fenced(ctx, store, func(epoch authority.Epoch) (workers.Record, error) {
		return store.Workers().Register(ctx, epoch, execution, session, generation, workers.KindChild, secret, false)
	})
	if err != nil {
		a.discard(ctx, session, nil)
		return "", nil, err
	}
	stream, err := workers.NewStream(ctx, store.Workers(), workers.Opening{Execution: execution, Session: session, Generation: generation,
		Proof: secret, Process: a.processKey()})
	if err != nil {
		log.Warn().Str("session", session).Str("execution", execution).Err(err).
			Msg("Failed to open stream for background subagent, ending execution")
		a.endUnopened(ctx, store, workers.Ident{Epoch: record.Epoch, Execution: record.Execution, Session: record.Session,
			Generation: record.Generation, Sequence: record.Sequence + 1})
		return "", nil, err
	}
	return session, stream, nil
}

// endUnopened finishes an execution after its stream fails to open and deletes its unstarted session.
func (a *Agent) endUnopened(ctx context.Context, store sessions.Store, at workers.Ident) {
	if _, err := store.Workers().Persist(ctx, at, workers.OpFinish, json.RawMessage(`{}`)); err != nil {
		log.Warn().Str("session", at.Session).Str("execution", at.Execution).Err(err).
			Msg("Failed to finish unopened subagent execution, leaving session intact")
		return
	}
	a.discard(ctx, at.Session, nil)
}

// created sends the initial session.create operation on a reserved subagent's stream and verifies the returned session ID.
func (a *Agent) created(ctx context.Context, session string, stream *workers.Stream, create workers.Create) (string, *workers.Stream,
	error) {
	answered, err := workers.CreateSession(ctx, stream, create)
	if err == nil && answered != session {
		err = &fault.StoreError{Kind: fault.ErrPermanent, Text: "The session store created a different session than expected, so the " +
			"subagent did not start. Run /storage repair to check the store.", Err: fmt.Errorf("session create for %s returned %s", session,
			answered)}
	}
	if err != nil {
		a.discard(ctx, session, stream)
		return "", nil, err
	}
	return session, stream, nil
}

// discard finishes the subagent execution if open and deletes its unstarted session.
func (a *Agent) discard(ctx context.Context, session string, stream *workers.Stream) {
	if stream != nil {
		if err := workers.Finish(ctx, stream); err != nil && !a.endStopped(ctx, stream, err) {
			log.Warn().Str("session", session).Err(err).Msg("Failed to finish unstarted subagent execution, leaving session intact")
			return
		}
	}
	store, err := a.store()
	if err != nil {
		log.Warn().Str("session", session).Err(err).Msg("Failed to delete session for unstarted subagent")
		return
	}
	if _, err := store.Delete(ctx, session); err != nil {
		log.Warn().Str("session", session).Err(err).Msg("Failed to delete session for unstarted subagent")
	}
}

// closeExecution finishes the subagent's execution stream, handling stale generations or permanently refused writes.
func (c *child) closeExecution() {
	if c.stream == nil {
		return
	}
	ctx := context.WithoutCancel(c.a.ctx)
	err := workers.Finish(ctx, c.stream)
	at := c.stream.At()
	switch {
	case err == nil:
	case errors.Is(err, fault.ErrStaleGeneration), errors.Is(err, fault.ErrStaleEpoch):
		log.Debug().Str("session", at.Session).Str("execution", at.Execution).Err(err).Msg("Finished subagent execution had already ended")
	case c.a.endStopped(ctx, c.stream, err):
	default:
		log.Warn().Str("session", at.Session).Str("execution", at.Execution).Err(err).Msg("Failed to end finished subagent execution")
	}
}

// endStopped persists execution.finish directly when the stream stopped on a permanently refused write.
func (a *Agent) endStopped(ctx context.Context, stream *workers.Stream, err error) bool {
	if _, stopped := errors.AsType[*workers.Stopped](err); !stopped {
		return false
	}
	store, failure := a.store()
	return failure == nil && endRefused(ctx, store, stream, false, err)
}

// fixedModel returns the effective model name for a fixed-backend placement.
func (p *placement) fixedModel(parent *run, a *Agent) string {
	if p.fixed == nil {
		return ""
	}
	if p.model != "" || p.fixed.Mode == provider.ModeACP {
		return p.model
	}
	_, route, _ := a.parentRoute(parent, p)
	return route.Model
}

// turn executes a single subagent turn with text and media, cancellable via interrupt.
func (c *child) turn(ctx context.Context, text string, media []*sessionsv1.Media) error {
	a, r := c.a, c.r
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	c.mu.Lock()
	c.cancel, c.exit = cancel, ""
	stopping := c.stopping
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.cancel = nil
		c.mu.Unlock()
	}()
	// Apply any pending interruption immediately before starting.
	if stopping != nil {
		cancel(stopping)
	}
	r.mu.Lock()
	r.markBusy(true)
	r.stop = func() { cancel(errDelegationEnded) }
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.markBusy(false)
		r.stop = nil
		r.mu.Unlock()
	}()
	finish, err := a.enter(ctx, r, "")
	if err != nil {
		return err
	}
	err = a.turn(ctx, r, queued{text: text, media: media, dataUse: a.floor(r), byline: byline{author: c.author}})
	finish(outcome(ctx, err))
	return err
}

// turned holds the output and termination state of a completed subagent turn.
type turned struct {
	reply    string
	messages []*sessionsv1.Message
	err      error
	stopped  bool
	// Elapsed quiet duration if stopped by the stale heartbeat check (0 otherwise).
	staleAfter time.Duration
}

// collect reads the subagent session messages and extracts the final assistant reply.
func (c *child) collect(ctx context.Context, err error, stopped bool) turned {
	out := turned{err: err, stopped: stopped}
	store, serr := c.a.store()
	if serr != nil {
		return out
	}
	out.messages, _ = store.Messages(context.WithoutCancel(ctx), c.session(), sessions.Model)
	for i := len(out.messages) - 1; i >= 0; i-- {
		m := out.messages[i]
		if m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && len(m.GetToolCalls()) == 0 && m.GetFinishReason() != verificationRequired {
			out.reply = strings.TrimSpace(transport.StripReasoning(m.GetText()))
			break
		}
		if m.GetRole() == sessionsv1.Role_ROLE_USER && m.GetDisplay() != "hidden" {
			break
		}
	}
	return out
}

// execute runs the subagent task lifecycle: checking pre-start stops, awaiting the turn, validating output, and releasing resources.
func (c *child) execute(ctx context.Context) (e *entry) {
	// A subagent is not the unattended run its parent serves: its hooks, tools and extensions read no run identity.
	ctx = runs.Outside(ctx)
	a := c.a
	c.mu.Lock()
	c.status, c.started, c.last = "running", time.Now(), time.Now()
	cancelled := c.cancelled
	c.mu.Unlock()
	c.reads = a.tools.KnownReads(c.cfg, c.owner)
	defer c.cleanup()
	defer func() {
		if p := recover(); p != nil {
			log.Error().Str("error", fmt.Sprint(p)).Msgf("[subagent-%d] failed", c.index)
			late := c.closeSteering()
			e = failedEntry(c.index, "error", fmt.Sprint(p), c.elapsed())
			e.role = c.role
			c.finishFailed(e, late, fmt.Sprint(p))
		}
	}()
	if cancelled != "" {
		// Parent cancellation beat auto-resume before start, so leave the worktree for the parent and suppress parent notices.
		c.tree = nil
		e = failedEntry(c.index, "interrupted", cancelled, 0)
		e.role, e.Route, e.UnstartedAuto = c.role, c.routeReport(), true
		return c.finishFailed(e, c.closeSteering(), cancelled)
	}
	if stop := c.stopAsked(); stop != nil {
		// Cancelled while queued before starting execution.
		e = failedEntry(c.index, "interrupted", stop.Error(), 0)
		e.role, e.Route = c.role, c.routeReport()
		return c.finishFailed(e, c.closeSteering(), stop.Error())
	}
	c.transcript.started(c.cfg, c.goal)
	c.publish(c.event("start"))
	stop, givenUp := c.heartbeat(ctx)
	defer stop()
	text, media := c.goalMessage(ctx)
	result, failure := c.await(ctx, text, media, givenUp)
	if failure != nil {
		return failure
	}
	outcome := c.validate(ctx, &result)
	late := c.closeSteering()
	e = c.entry(result, outcome, late)
	c.siblingWrites(e)
	c.processes(e)
	c.complete(e)
	return c.finishTree(e)
}

func (c *child) elapsed() float64 { return seconds(time.Since(c.started)) }

// goalMessage prepares the initial goal prompt and attaches native images or vision_analyze path hints.
func (c *child) goalMessage(ctx context.Context) (string, []*sessionsv1.Media) {
	if len(c.images) == 0 {
		return c.goal, nil
	}
	settings := c.a.settings(c.r)
	_, route, err := c.a.current(c.r)
	if err == nil && c.a.helpers(c.r, settings, route).NativeImages(ctx) {
		var media []*sessionsv1.Media
		var skipped []string
		for _, ref := range c.images {
			m, err := c.image(ctx, settings, ref)
			if err != nil {
				skipped = append(skipped, ref)
				continue
			}
			media = append(media, m)
		}
		if len(skipped) > 0 {
			log.Warn().Msgf("delegate_task: skipped %s for subagent: %s", strs.Count(len(skipped), "unreadable image"),
				strings.Join(skipped[:min(3, len(skipped))], ", "))
		}
		if len(media) > 0 {
			return c.goal, media
		}
		return c.goal, nil
	}
	var hints []string
	for _, ref := range c.images {
		switch {
		case strings.HasPrefix(ref, "data:image/"):
			log.Warn().Msg("delegate_task: inline data-URL image dropped for a non-vision subagent")
		case strings.HasPrefix(ref, "http://") || strings.HasPrefix(ref, "https://"):
			hints = append(hints, "[Image attached: "+ref+"]")
		default:
			if fsx.IsFile(c.imagePath(ref)) {
				hints = append(hints, "[Image attached at: "+ref+"]")
			} else {
				log.Warn().Msg("delegate_task: image path not found, not forwarded: " + ref)
			}
		}
	}
	if len(hints) == 0 {
		return c.goal, nil
	}
	return c.goal + "\n\n" + strings.Join(hints, "\n") + "\nUse vision_analyze to inspect these images.", nil
}

// image loads, decodes, or downloads a task image attachment into Media.
func (c *child) image(ctx context.Context, settings *config.Config, ref string) (*sessionsv1.Media, error) {
	var data []byte
	var kind string
	switch {
	case strings.HasPrefix(ref, "data:image/"):
		header, body, ok := strings.Cut(strings.TrimPrefix(ref, "data:"), ",")
		if !ok || !strings.HasSuffix(header, ";base64") {
			return nil, errors.New("not a base64 data URL")
		}
		decoded, err := base64.StdEncoding.DecodeString(body)
		if err != nil {
			return nil, err
		}
		data, kind = decoded, strings.TrimSuffix(header, ";base64")
	case strings.HasPrefix(ref, "http://") || strings.HasPrefix(ref, "https://"):
		if !web.SafeURL(settings, ref) {
			return nil, errors.New("blocked address")
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, ref, nil)
		if err != nil {
			return nil, err
		}
		response, err := web.Client(settings, 30*time.Second, true).Do(request)
		if err != nil {
			return nil, err
		}
		defer response.Body.Close()
		if response.StatusCode/100 != 2 {
			return nil, fmt.Errorf("HTTP %d", response.StatusCode)
		}
		if data, err = io.ReadAll(io.LimitReader(response.Body, maxChildImage+1)); err != nil {
			return nil, err
		}
		kind, _, _ = mime.ParseMediaType(response.Header.Get("Content-Type"))
	default:
		path := c.imagePath(ref)
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			return nil, errors.New("no such file")
		}
		if info.Size() > maxChildImage {
			return nil, errors.New("too large")
		}
		if data, err = os.ReadFile(path); err != nil {
			return nil, err
		}
		kind = mime.TypeByExtension(strings.ToLower(filepath.Ext(path)))
	}
	if len(data) > maxChildImage {
		return nil, errors.New("too large")
	}
	if !strings.HasPrefix(kind, "image/") {
		kind = http.DetectContentType(data)
	}
	if !strings.HasPrefix(kind, "image/") {
		return nil, errors.New("not an image")
	}
	return &sessionsv1.Media{MimeType: kind, Data: data}, nil
}

// imagePath resolves a local image path relative to the parent session directory.
func (c *child) imagePath(ref string) string {
	path := fsx.ExpandHome(ref)
	if !filepath.IsAbs(path) {
		path = filepath.Join(c.parentDirectory(), path)
	}
	return path
}

// parentDirectory returns the parent session's working directory.
func (c *child) parentDirectory() string {
	store, err := c.a.store()
	if err != nil {
		return ""
	}
	session, err := store.Get(c.a.ctx, c.owner)
	if err != nil {
		return ""
	}
	return session.GetDirectory()
}

// heartbeat periodically updates session activity and signals givenUp if the subagent stalls across consecutive beats.
func (c *child) heartbeat(ctx context.Context) (func(), <-chan struct{}) {
	done, givenUp, ended := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		defer c.a.sparedFor(c.r, c.r.profileName(), "watching a subagent's progress")
		ticker := time.NewTicker(heartbeatEvery)
		defer ticker.Stop()
		last, stale := c.fingerprint(), 0
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			// Persists the latest terminal working directory in case the process is killed.
			c.checkpoint()
			now := c.fingerprint()
			if now != last {
				last, stale = now, 0
			} else {
				stale++
			}
			cycles := staleIdle
			if now.tool != "" {
				cycles = staleInTool
			}
			if stale >= cycles {
				log.Warn().Msgf("Subagent %d appears stale (no progress for %d heartbeat cycles, tool=%s), abandoning its wait", c.index,
					stale, cmp.Or(now.tool, "<none>"))
				c.mu.Lock()
				c.doing, c.staleAfter = "stale", time.Duration(cycles)*heartbeatEvery
				c.mu.Unlock()
				c.interrupt("subagent went stale")
				close(givenUp)
				return
			}
			maxIter := c.a.settings(c.r).GetInt(agentconfig.MaxTurns)
			c.mu.Lock()
			desc := fmt.Sprintf("Subagent %d is working.", c.index)
			step := fmt.Sprintf("step %d", c.calls)
			if maxIter > 0 {
				step += fmt.Sprintf(" of %d", maxIter)
			}
			switch {
			case c.tool != "":
				desc = fmt.Sprintf("Subagent %d is running %s, %s.", c.index, c.tool, step)
			case c.doing != "":
				desc = fmt.Sprintf("Subagent %d: %s, %s.", c.index, c.doing, step)
			}
			c.mu.Unlock()
			// Record activity on the subagent's own session without overwriting the parent session's activity.
			unknown := sessions.ProvenanceUnknown
			if err := workers.TouchActivity(c.a.ctx, c.stream, workers.Activity{Description: &desc, Provenance: &unknown}); err != nil {
				log.Debug().Str("session", c.session()).Err(err).Msg("Failed to update subagent activity status")
			}
		}
	}()
	var once sync.Once
	// Wait for the heartbeat goroutine to exit before cleanup clears activity.
	return func() {
		once.Do(func() { close(done) })
		<-ended
	}, givenUp
}

// childTimeout returns the configured subagent inactivity timeout (0 disables it).
func childTimeout(settings *config.Config) time.Duration {
	return max(settings.GetDuration(delegationconfig.ChildTimeout), 0)
}

// await runs the subagent turn while monitoring active-time inactivity and handling stale-grace recovery.
func (c *child) await(ctx context.Context, text string, media []*sessionsv1.Media, givenUp <-chan struct{}) (turned, *entry) {
	limit := childTimeout(c.cfg)
	done := make(chan error, 1)
	workerID := make(chan uint64, 1)
	runCtx, stopRun := context.WithCancelCause(context.WithoutCancel(ctx))
	defer stopRun(nil)
	go func() {
		workerID <- goroutineID()
		var err error
		profile, session := c.r.profileName(), c.r.sessionID()
		func() {
			defer func() {
				if p := recover(); p != nil {
					// The stack goes to the profile's error log, and the parent reads the failure (crash.go).
					err = crashed(profile, session, "running a subagent", p)
				}
			}()
			err = c.turn(runCtx, text, media)
		}()
		done <- err
	}()
	parentStop := ctx.Done()
	timedOut, finished := false, false
	var err error
	func() {
		// Track only active process time so host sleep or pauses do not cause false timeouts.
		clock := newAwake(livenessPoll)
		var idle time.Duration
		warnAt := time.Duration(float64(limit) * timeoutWarning)
		warned := false
		last := c.fingerprint()
		for {
			var tick <-chan time.Time
			if limit > 0 {
				tick = time.After(min(livenessPoll, max(limit-idle, 0)))
			}
			select {
			case err = <-done:
				finished = true
				return
			case <-givenUp:
				return
			case <-parentStop:
				stopRun(context.Cause(ctx))
				c.interrupt("parent agent interrupted")
				parentStop = nil
				continue
			case <-tick:
			}
			ran := clock.look(time.Now())
			if now := c.fingerprint(); now != last {
				last, idle, warned = now, 0, false
				continue
			}
			if idle += ran; idle >= limit {
				timedOut = true
				return
			}
			if !warned && idle >= warnAt {
				warned = true
				c.take(&steer{from: fromSystem, text: fmt.Sprintf("[delegation budget warning] No progress signal for %.0fs of your %.0fs inactivity "+
					"window. Finish the current step and return your summary now. The work is discarded if the window elapses.", idle.Seconds(),
					limit.Seconds())})
			}
		}
	}()
	c.mu.Lock()
	staleAfter := c.staleAfter
	c.mu.Unlock()
	if !timedOut && staleAfter == 0 {
		return c.collect(ctx, err, ctx.Err() != nil || errors.Is(err, context.Canceled)), nil
	}
	var gid uint64
	select {
	case gid = <-workerID:
	default:
	}
	var workerStack string
	if !finished && c.fingerprint().calls == 0 && gid != 0 {
		workerStack = goroutineStack(gid)
	}
	late, closed := "", false
	if staleAfter == 0 {
		// Close steering before interrupting so concurrent steering messages are preserved or rejected cleanly.
		late, closed = c.closeSteering(), true
		c.interrupt("subagent timed out")
	}
	// Allows a brief grace period for a stale subagent to finish unwinding and deliver its partial/final result.
	if !finished {
		select {
		case err = <-done:
			finished = true
		case <-time.After(staleGrace):
		}
	}
	if finished && staleAfter != 0 {
		log.Info().Msgf("Subagent %d settled inside the %.1fs stale-result grace window, collecting its real result", c.index,
			staleGrace.Seconds())
		result := c.collect(ctx, err, ctx.Err() != nil || errors.Is(err, context.Canceled))
		// Record stale timeout metadata when unwinding stopped due to the heartbeat check.
		if result.stopped {
			result.staleAfter = staleAfter
		}
		return result, nil
	}
	if !finished {
		// Defer resource release until the still-unwinding turn exits.
		c.mu.Lock()
		c.unwinding = done
		c.mu.Unlock()
	}
	if !closed {
		late = c.closeSteering()
	}
	duration := c.elapsed()
	calls := c.fingerprint().calls
	cause := limit
	if staleAfter != 0 {
		cause = staleAfter
	}
	log.Warn().Msgf("Subagent %d timed out after %.1fs", c.index, duration)
	diagnostic := ""
	if calls == 0 {
		if workerStack == "" && gid != 0 {
			workerStack = goroutineStack(gid)
		}
		if diagnostic = c.diagnose(cause, duration, workerStack); diagnostic != "" {
			log.Warn().Msgf("Subagent %d 0-API-call timeout, diagnostic written to %s", c.index, diagnostic)
		}
	}
	var reason string
	switch {
	case staleAfter != 0:
		reason = fmt.Sprintf("The subagent stopped making progress after %s with no activity for %s and was cancelled.",
			strs.Count(calls, "model call"), strs.About(staleAfter))
	case calls == 0:
		reason = fmt.Sprintf("The subagent timed out after %s before its first model call. Building its prompt, resolving an account, or "+
			"connecting to the provider may be stuck.", strs.About(limit))
	default:
		reason = fmt.Sprintf("The subagent timed out after %s and %s with no progress. A provider request or network connection "+
			"likely stalled.", strs.About(limit), strs.Count(calls, "model call"))
	}
	if diagnostic != "" {
		reason += " Details are in " + diagnostic + "."
	}
	e := &entry{TaskIndex: c.index, Status: "timeout", Error: reason, ExitReason: "timeout", APICalls: calls, Duration: duration, role: c.role,
		TimeoutSeconds: new(cause.Seconds()), TimedOutAfter: new(duration), DiagnosticPath: diagnostic}
	e.TimeoutPhase = "after_llm_calls"
	if calls == 0 {
		e.TimeoutPhase = "before_first_llm_call"
	}
	if last := c.fingerprint().last; !last.IsZero() {
		e.LastEventAge = new(math.Round(time.Since(last).Seconds()*100) / 100)
	}
	return turned{}, c.finishFailed(e, late, "Timed out after "+strs.About(time.Duration(duration*float64(time.Second)))+".")
}

// allRuntimeStacks snapshots all goroutine stacks, growing the buffer up to 4 MiB when needed.
func allRuntimeStacks() string {
	const maxStackBytes = 4 << 20
	buf := make([]byte, 256<<10)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) || len(buf) >= maxStackBytes {
			return strings.TrimSpace(string(buf[:n]))
		}
		buf = make([]byte, min(2*len(buf), maxStackBytes))
	}
}

// goroutineStack returns goroutine gid's live stack trace at timeout, or "" if it already exited.
func goroutineStack(gid uint64) string {
	if gid == 0 {
		return ""
	}
	for _, block := range strings.Split(allRuntimeStacks(), "\n\n") {
		if stackID([]byte(block)) == gid {
			return block
		}
	}
	return ""
}

// formatG formats v compactly, trimming a trailing ".0".
func formatG(v float64) string {
	return strings.TrimSuffix(fmt.Sprintf("%g", v), ".0")
}

// diagnose writes a timeout diagnostic log when a subagent times out with zero API calls.
func (c *child) diagnose(timeout time.Duration, duration float64, worker string) string {
	settings := c.a.settings(c.r)
	dir := filepath.Join(settings.ProfileDir(settings.Profile()), "logs")
	now := time.Now()
	path := filepath.Join(dir, fmt.Sprintf("subagent-timeout-%s-%s.log", c.id, now.Format("20060102_150405")))
	c.mu.Lock()
	calls, tool, doing, last := c.calls, c.tool, c.doing, c.last
	c.mu.Unlock()
	_, route, _ := c.a.current(c.r)
	lines := []string{"# Subagent timeout diagnostic", "# Generated: " + now.Format("2006-01-02T15:04:05.000000"), "",
		"## Timeout", fmt.Sprintf("  task_index:        %d", c.index), "  subagent_id:       " + c.id,
		fmt.Sprintf("  configured_timeout: %ss", formatG(timeout.Seconds())), fmt.Sprintf("  actual_duration:   %.2fs", duration), "", "## Goal",
		strs.Clip(strings.TrimSpace(c.goal), 1000), "", "## Child config",
		"  model: " + route.Model, "  provider: " + route.Provider, "  api_mode: " + string(route.Mode), "  base_url: " + route.Shown(),
		fmt.Sprintf("  max_iterations: %d", settings.GetInt(agentconfig.MaxTurns)), "  platform: " + subagentSource, "  _delegate_role: " + c.role,
		fmt.Sprintf("  _delegate_depth: %d", c.depth), "", "## Toolsets", fmt.Sprintf("  enabled_toolsets:  %q", c.toolsets)}
	// Resolves the tools available to this subagent.
	env := &tools.Env{Cwd: c.cwd(), Config: settings, Platform: c.platform, Peer: c.peer, Delegated: c.delegated()}
	env.Device = c.a.tools.Device(env, c.session())
	var loaded []tools.Def
	var names []string
	for _, def := range c.a.tools.Offered(env) {
		if c.offers(def) {
			loaded, names = append(loaded, def), append(names, def.Name)
		}
	}
	if len(names) > 0 {
		lines = append(lines, fmt.Sprintf("  loaded tool count: %d", len(names)), fmt.Sprintf("  loaded tools:      %q", names))
	}
	lines = append(lines, "", "## Prompt / schema sizes",
		fmt.Sprintf("  system_prompt_bytes: %d", len(c.prompt)), fmt.Sprintf("  system_prompt_chars: %d", utf8.RuneCountInString(c.prompt)))
	if schemas, err := json.Marshal(tools.Definitions(loaded, env)); err == nil {
		lines = append(lines, fmt.Sprintf("  tool_schema_count: %d", len(loaded)), fmt.Sprintf("  tool_schema_bytes: %d", len(schemas)))
	} else {
		lines = append(lines, "  tool_schema: <error: "+err.Error()+">")
	}
	lines = append(lines, "", "## Activity summary", fmt.Sprintf("  api_call_count: %d", calls), "  current_tool: "+tool,
		"  last_activity_desc: "+doing, "  last_activity_ts: "+last.Format(time.RFC3339), "", "## Worker thread stack at timeout")
	if worker == "" {
		lines = append(lines, "  <no worker thread handle>")
	}
	for _, line := range strings.Split(strings.TrimRight(worker, "\n"), "\n") {
		if line != "" {
			lines = append(lines, "  "+line)
		}
	}
	lines = append(lines, "", "## All thread stacks at timeout")
	blocks := strings.Split(allRuntimeStacks(), "\n\n")
	for i, block := range blocks {
		if i >= 40 {
			lines = append(lines, fmt.Sprintf("  <%d more threads omitted>", len(blocks)-i))
			break
		}
		header, body, _ := strings.Cut(block, "\n")
		lines = append(lines, "  --- "+strings.TrimSuffix(header, ":")+" ---")
		for _, line := range strings.Split(body, "\n") {
			lines = append(lines, "    "+line)
		}
	}
	lines = append(lines, "", "## Notes", "  This file is written ONLY when a subagent times out with 0 API calls.",
		"  0-API-call timeouts mean the child never reached its first LLM request.", "  Common causes: oversized prompt rejected by provider, transport hang,",
		"  credential resolution stuck.")
	if err := logs.Note(path, strings.Join(lines, "\n")); err != nil {
		log.Warn().Msgf("Subagent timeout diagnostic dump failed: %v", err)
		return ""
	}
	logx.Prune(dir, "subagent-timeout-*.log", timeoutsKept)
	return path
}

// Maximum number of timeout diagnostic logs retained per profile.
const timeoutsKept = 20

// schemaOutcome records JSON Schema validation results and retry count.
type schemaOutcome struct {
	checked bool
	valid   bool
	errors  []string
	retries int
}

// validate checks the subagent's reply against output_schema, allowing one correction retry.
func (c *child) validate(ctx context.Context, result *turned) schemaOutcome {
	if c.schema == nil {
		return schemaOutcome{}
	}
	valid, errs, err := validateOutput(result.reply, c.schema)
	if err != nil {
		panic(err)
	}
	if valid || strings.TrimSpace(result.reply) == "" || result.stopped {
		return schemaOutcome{checked: true, valid: valid, errors: errs}
	}
	// Run the correction retry under the parent context.
	if err := c.turn(ctx, retryMessage(errs), nil); err != nil {
		log.Warn().Msgf("Subagent %d schema-retry turn failed: %v", c.index, err)
	}
	retried := c.collect(ctx, nil, false)
	if strings.TrimSpace(retried.reply) != "" {
		result.reply = retried.reply
	}
	result.messages = retried.messages
	valid, errs, err = validateOutput(result.reply, c.schema)
	if err != nil {
		panic(err)
	}
	return schemaOutcome{checked: true, valid: valid, errors: errs, retries: 1}
}

// entry builds the final result entry from the completed turn, usage, trace, schema outcome, and missed steering.
func (c *child) entry(result turned, schema schemaOutcome, late string) *entry {
	a := c.a
	reply := result.reply
	usable := reply != "" && reply != "(empty)"
	c.mu.Lock()
	exit, calls := c.exit, c.calls
	c.mu.Unlock()
	e := &entry{TaskIndex: c.index, APICalls: calls, Duration: c.elapsed(), Model: c.model, role: c.role}
	// Redact provider error strings using the profile's derived-secret policy.
	profile := ""
	if c.r != nil {
		profile = c.r.profileName()
	}
	interruptNote := ""
	switch {
	case result.stopped:
		e.Status, e.ExitReason = "interrupted", "interrupted"
		if partial := c.partial(result.messages); partial != "" && partial != reply {
			interruptNote, reply = cmp.Or(reply, "Operation interrupted."), partial
		}
		if reply == "" {
			interruptNote = cmp.Or(maskedFailure(profile, errorText(result.err)), "Operation interrupted.")
		}
		if result.staleAfter > 0 {
			// Stale heartbeat cancellations map to timeout status.
			e.Status, e.ExitReason = "timeout", "timeout"
			interruptNote = fmt.Sprintf("The subagent stopped making progress, with no activity for %s, so it was stopped.",
				strs.About(result.staleAfter))
		}
	case result.err != nil:
		e.Status, e.ExitReason = "failed", "error"
	default:
		e.ExitReason = cmp.Or(exit, "completed")
		e.Status = "failed"
		if usable {
			e.Status = "completed"
		}
	}
	e.Summary = &reply
	e.Truncated = e.ExitReason == "max_iterations"
	settings := a.settings(c.r)
	if store, err := a.store(); err == nil {
		if session, err := store.Get(a.ctx, c.session()); err == nil {
			u := session.GetUsage()
			e.Tokens = &usage{Input: u.GetInput(), Output: u.GetOutput()}
			e.cost = cmp.Or(u.GetActualCost(), u.GetEstimatedCost())
			e.Cost, e.CostStatus = new(math.Round(e.cost*1e6)/1e6), cmp.Or(u.GetCostStatus(), "unknown")
			e.Model = cmp.Or(session.GetModel(), e.Model)
		}
	}
	e.ToolTrace = trace(settings, result.messages)
	e.Route = c.routeReport()
	if e.Status == "failed" {
		e.Error = cmp.Or(maskedFailure(profile, errorText(result.err)), "Subagent did not produce a response.")
		e.FailureReason = failureReason(result.err)
		// Store-level refusals do not expose a reset delay.
		if _, refused := fault.Refused(result.err); e.FailureReason != "" && !refused {
			if resets := limitResetAt(result.err); !resets.IsZero() {
				e.FailureResetsAt = new(unixSeconds(resets))
			}
		}
	} else if interruptNote != "" {
		e.Error = interruptNote
	}
	if schema.checked {
		e.SchemaValid, e.SchemaRetries = new(schema.valid), schema.retries
		if !schema.valid && len(schema.errors) > 0 {
			e.SchemaErrors = schema.errors
		}
		if !schema.valid && usable {
			retryNote := ""
			if schema.retries != 0 {
				retryNote = " (after 1 retry)"
			}
			e.SchemaNote = "Final answer does not satisfy the declared output_schema" + retryNote + ". `summary` is the child's raw, UNVALIDATED final " +
				"text, so extract what you need from it yourself (see schema_errors) rather than re-running the task."
		}
	}
	if strings.TrimSpace(late) != "" {
		e.MissedSteer = late
		note := "[steer did not land because the subagent finished before it could be delivered: " + late + "]"
		if reply != "" {
			e.Summary = text(reply + "\n\n" + note)
		} else {
			e.Summary = &note
		}
	}
	return e
}

// routeReport builds routing telemetry for backend-placed subagents, or nil if none.
func (c *child) routeReport() *routed {
	if c.place == nil || c.place.report == nil || c.r == nil {
		return nil
	}
	a := c.a
	report := *c.place.report
	_, route, _ := a.current(c.r)
	report.Provider, report.Model, report.ReasoningEffort = route.Provider, route.Model, a.effort(c.r)
	if c.place.tier != "" {
		report.ServiceTier = provider.TierWord(c.place.tier)
	}
	c.r.mu.Lock()
	report.FallbackActivate = c.r.failover != nil && c.r.failover.active.Model != ""
	c.r.mu.Unlock()
	return &report
}

// failureReason classifies a turn error into a resume-eligibility reason string.
func failureReason(err error) string {
	if failure, ok := errors.AsType[*provider.APIError](err); ok {
		return cmp.Or(string(failure.Reason), string(failure.Kind))
	}
	if unready, ok := errors.AsType[*credentials.Unready](err); ok {
		switch unready.Stop {
		case credentials.StopWaiting:
			return string(provider.ReasonRateLimit)
		case credentials.StopBilling:
			return string(provider.ReasonBilling)
		case credentials.StopSignIn:
			return string(provider.ReasonAuthPermanent)
		}
		return ""
	}
	if refusal, ok := fault.Refused(err); ok {
		return refusal.Reason
	}
	return ""
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// partial returns the last non-empty assistant text produced before interruption.
func (c *child) partial(messages []*sessionsv1.Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m.GetRole() != sessionsv1.Role_ROLE_ASSISTANT {
			continue
		}
		if t := strings.TrimSpace(m.GetText()); t != "" && t != "Operation interrupted." {
			return t
		}
	}
	return ""
}

// finishFailed publishes completion events and cleans up worktree state for a failed subagent.
func (c *child) finishFailed(e *entry, late, preview string) *entry {
	event := c.event("complete")
	event.Status, event.DurationSeconds, event.FailureReason = e.Status, e.Duration, e.FailureReason
	event.Text = childText(c.cfg, preview, false)
	c.publish(event)
	c.transcript.completed(c.cfg, e.Status, e.Duration, "")
	if late != "" {
		e.MissedSteer = late
		e.Error += " [steer did not land before the subagent stopped: " + late + "]"
	}
	c.siblingWrites(e)
	return c.finishTree(e)
}

// finishTree settles auto-resume state, finalizes or preserves the worktree, and redacts the result entry.
func (c *child) finishTree(e *entry) *entry {
	keep := c.settle(e)
	if c.tree != nil {
		var left worktrees.Leftover
		if keep {
			left = c.a.worktrees.KeepSubagent(*c.tree)
		} else {
			left = c.a.worktrees.FinishSubagent(c.cfg, *c.tree)
		}
		e.Worktree = &worktreeReport{Path: left.Path, Branch: left.Branch, Commits: left.Commits, Dirty: left.Dirty, Pruned: left.Pruned,
			Archive: left.Archive, Failed: left.Failed, Note: left.Note}
		c.tree = nil
	}
	return redacted(c.cfg, e)
}

// redacted applies configured secret masking to parent-facing fields while saving fully redacted copies for disk.
func redacted(cfg *config.Config, e *entry) *entry {
	if e.Summary != nil {
		e.forced = childText(cfg, *e.Summary, true)
		e.Summary = text(childText(cfg, *e.Summary, false))
	}
	e.Error = childText(cfg, e.Error, false)
	e.MissedSteer = childText(cfg, e.MissedSteer, false)
	for i := range e.SchemaErrors {
		e.SchemaErrors[i] = childText(cfg, e.SchemaErrors[i], false)
	}
	return e
}

// Maximum modified file paths listed in the stale-read reminder.
const siblingPaths = 8

// siblingWrites appends a reminder if the subagent modified files previously read by the parent.
func (c *child) siblingWrites(e *entry) {
	if len(c.reads) == 0 {
		return
	}
	set := map[string]bool{}
	for _, paths := range c.a.tools.WritesSince(c.cfg, c.owner, c.started, c.reads) {
		for _, p := range paths {
			set[p] = true
		}
	}
	if len(set) == 0 {
		return
	}
	paths := slices.Sorted(maps.Keys(set))
	named := strings.Join(paths[:min(len(paths), siblingPaths)], ", ")
	if len(paths) > siblingPaths {
		named += fmt.Sprintf(" (+%d more)", len(paths)-siblingPaths)
	}
	reminder := "\n\n[NOTE: subagent modified files the parent previously read. Re-read before editing: " + named + "]"
	if e.summaryText() != "" {
		e.Summary = text(e.summaryText() + reminder)
	} else {
		e.Stale = paths
	}
}

// Maximum command length included in process summary lines.
const processCommandChars = 200

// processes records process handoffs, orphaned running jobs, and unconsumed finished jobs.
func (c *child) processes(e *entry) {
	c.mu.Lock()
	e.HandedOff = slices.Clone(c.handed)
	c.mu.Unlock()
	if c.a.terminal == nil {
		return
	}
	jobs := c.a.terminal.Jobs
	for _, view := range jobs.Views(c.session()) {
		if view.Status == "running" {
			command := strs.Head(childText(c.cfg, view.Command, false), processCommandChars)
			e.Orphaned = append(e.Orphaned, orphan{Process: view.ID, Command: command, Runtime: int(math.RoundToEven(time.Since(view.Started).Seconds()))})
		}
	}
	// Finished jobs with an exit code whose completion nobody read: no wait, log, kill or acknowledged poll, and no poll that saw it exit.
	for _, view := range jobs.Unread(c.session()) {
		command := strs.Head(childText(c.cfg, view.Command, false), processCommandChars)
		e.Unread = append(e.Unread, unread{Process: view.ID, Command: command, Code: view.Code, Tail: unreadTail(childText(c.cfg, view.Tail, false))})
	}
}

// unreadChars bounds the trailing process output included in parent-facing subagent results.
const unreadChars = 600

// unreadTail returns the trailing unreadChars of output, prepending a truncation notice if longer.
func unreadTail(output string) string {
	total := utf8.RuneCountInString(output)
	if total <= unreadChars {
		return output
	}
	return fmt.Sprintf("[%d earlier characters not shown. Read the full output with process action=log.]\n...", total-unreadChars) +
		strs.Tail(output, unreadChars)
}

// complete publishes the final completion event with usage, file tracking, and output previews.
func (c *child) complete(e *entry) {
	settings := c.a.settings(c.r)
	event := c.event("complete")
	event.Status, event.DurationSeconds, event.ApiCalls, event.FailureReason = e.Status, e.Duration, int32(e.APICalls), e.FailureReason
	summary := cmp.Or(e.summaryText(), e.Error)
	event.Text, event.Summary = summary, summary
	if store, err := c.a.store(); err == nil {
		if session, err := store.Get(c.a.ctx, c.session()); err == nil {
			u := session.GetUsage()
			event.InputTokens, event.OutputTokens, event.ReasoningTokens = u.GetInput(), u.GetOutput(), u.GetReasoning()
			event.Cost = cmp.Or(u.GetActualCost(), u.GetEstimatedCost())
		}
	}
	event.FilesRead = c.a.tools.KnownReads(settings, c.session())
	var written []string
	for session, paths := range c.a.tools.WritesSince(settings, "", c.started, nil) {
		if session == c.session() {
			written = append(written, paths...)
		}
	}
	slices.Sort(written)
	event.FilesWritten = written
	event.OutputTail = c.outputTail(settings)
	c.publish(event)
	c.transcript.completed(c.cfg, e.Status, e.Duration, summary)
}

// outputTail returns previews of the last eight tool outputs in chronological order.
func (c *child) outputTail(settings *config.Config) []*agentv1.SubagentOutput {
	store, err := c.a.store()
	if err != nil {
		return nil
	}
	messages, err := store.Messages(c.a.ctx, c.session(), sessions.Model)
	if err != nil {
		return nil
	}
	given := map[string]string{}
	for _, m := range messages {
		// Redact tool call arguments according to parent display rules before extracting subjects.
		for _, call := range c.a.showMessage(settings, m).GetToolCalls() {
			given[call.GetId()] = cmp.Or(call.GetShown(), call.GetArguments())
		}
	}
	var tail []*agentv1.SubagentOutput
	for i := len(messages) - 1; i >= 0 && len(tail) < 8; i-- {
		m := messages[i]
		if m.GetRole() != sessionsv1.Role_ROLE_TOOL {
			continue
		}
		content := childText(settings, m.GetText(), false)
		failed := m.GetFailed() || looksFailed(content)
		def, known := c.a.tools.Def(m.GetToolName())
		title := cmp.Or(m.GetToolName(), "Tool")
		if known {
			title = def.Label()
		}
		tail = append(tail, &agentv1.SubagentOutput{Tool: title, Preview: gave(def, m.GetShown(), content, given[m.GetToolCallId()], failed),
			Error: failed})
	}
	slices.Reverse(tail)
	return tail
}

// gave selects the best single-line preview for a tool result: shown text, error text, plain unwrapped text, or call subject.
func gave(def tools.Def, shown, content, args string, failed bool) string {
	plain := func(text string) bool {
		text = strings.TrimSpace(text)
		return text != "" && !strings.HasPrefix(text, "{") && !strings.HasPrefix(text, "[") && !strings.HasPrefix(text, "data:") &&
			!strings.HasPrefix(text, tools.SpillTag)
	}
	single := func(text string) bool { return plain(text) && !strings.Contains(strings.TrimSpace(text), "\n") }
	switch {
	case single(shown):
		return strings.TrimSpace(shown)
	case failed && plain(tools.ErrorText(content)):
		return strs.Line(tools.ErrorText(content))
	case single(tools.Unwrapped(content)):
		return strings.TrimSpace(tools.Unwrapped(content))
	}
	return def.SubjectOf(args)
}

// looksFailed reports whether a tool output indicates an error via JSON fields or line prefixes.
func looksFailed(content string) bool {
	trimmed := strings.TrimSpace(content)
	if strings.HasPrefix(trimmed, "{") {
		var body struct {
			Error  any    `json:"error"`
			Status string `json:"status"`
		}
		if json.Unmarshal([]byte(trimmed), &body) == nil {
			if body.Error != nil && body.Error != false && body.Error != "" {
				return true
			}
			switch strings.ToLower(strings.TrimSpace(body.Status)) {
			case "error", "failed", "failure", "timeout":
				return true
			}
		}
	}
	first, _, _ := strings.Cut(trimmed, "\n")
	first = strings.ToLower(strings.TrimSpace(first))
	for _, marker := range []string{"error:", "failed:", "traceback ", "exception:"} {
		if strings.HasPrefix(first, marker) {
			return true
		}
	}
	return false
}

// trace builds a chronological tool-call summary pairing parallel calls with their results.
func trace(settings *config.Config, messages []*sessionsv1.Message) []step {
	var out []step
	byID := map[string]int{}
	for _, m := range messages {
		switch m.GetRole() {
		case sessionsv1.Role_ROLE_ASSISTANT:
			for _, call := range m.GetToolCalls() {
				shown := cmp.Or(call.GetShown(), call.GetArguments())
				out = append(out, step{Tool: cmp.Or(call.GetName(), "unknown"), ArgsBytes: utf8.RuneCountInString(shown),
					Input: argumentSummary(settings, shown)})
				if call.GetId() != "" {
					byID[call.GetId()] = len(out) - 1
				}
			}
		case sessionsv1.Role_ROLE_TOOL:
			i, ok := byID[m.GetToolCallId()]
			if !ok {
				if m.GetToolCallId() != "" || len(out) == 0 {
					continue
				}
				i = len(out) - 1
			}
			size := utf8.RuneCountInString(m.GetText())
			status := "ok"
			if m.GetFailed() || looksFailed(m.GetText()) {
				status = "error"
			}
			out[i].Result, out[i].Status = &size, status
		}
	}
	return out
}

// Argument keys treated as file or URL targets in tool traces.
var targetKeys = []string{"cwd", "destination_path", "directory", "dst", "endpoint", "file_path", "new_path", "old_path", "path", "source_path",
	"src", "target_path", "url", "urls"}

// Bounds for tool trace argument summaries in parent context.
const (
	traceKeys      = 64
	traceKeyChars  = 128
	traceTargets   = 16
	traceTargetLen = 1024
)

// argumentSummary extracts bounded key names and sanitized targets from tool arguments.
func argumentSummary(settings *config.Config, arguments string) summary {
	out := summary{Keys: []string{}, Targets: map[string]any{}}
	var args map[string]any
	if json.Unmarshal([]byte(arguments), &args) != nil {
		return out
	}
	for _, key := range slices.Sorted(maps.Keys(args)) {
		if len(out.Keys) < traceKeys {
			out.Keys = append(out.Keys, strs.Clip(childText(settings, key, false), traceKeyChars))
		}
		lower := strings.ToLower(key)
		if !slices.Contains(targetKeys, lower) {
			continue
		}
		if cleaned := boundTarget(settings, lower, args[key]); cleaned != nil {
			out.Targets[lower] = cleaned
		}
	}
	if len(args) > traceKeys {
		out.Keys = append(out.Keys, fmt.Sprintf("... %d more", len(args)-traceKeys))
	}
	return out
}

// boundTarget sanitizes and bounds a single path or URL target, returning nil if unusable.
func boundTarget(settings *config.Config, key string, value any) any {
	if list, ok := value.([]any); ok {
		var cleaned []any
		for _, item := range list[:min(traceTargets, len(list))] {
			if c := boundTarget(settings, key, item); c != nil {
				cleaned = append(cleaned, c)
			}
		}
		if len(cleaned) == 0 {
			return nil
		}
		if len(list) > traceTargets {
			cleaned = append(cleaned, fmt.Sprintf("... %d more", len(list)-traceTargets))
		}
		return cleaned
	}
	s, ok := value.(string)
	if !ok || s == "" {
		return nil
	}
	bounded := strs.Clip(childText(settings, s, false), traceTargetLen)
	if key != "url" && key != "urls" && key != "endpoint" {
		return bounded
	}
	parsed, err := url.Parse(bounded)
	if err != nil {
		return nil
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return bounded
	}
	host := parsed.Hostname()
	if host == "" {
		return nil
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port := parsed.Port(); port != "" {
		host += ":" + port
	}
	return parsed.Scheme + "://" + host + parsed.Path
}

// cleanup removes the subagent from the spawn tree, releases resources, and schedules letGo after any unwinding turn exits.
func (c *child) cleanup() {
	// Unblock prompt-cache siblings even if the run exited without a reply.
	c.began()
	c.a.tree.remove(c)
	c.release()
	if c.tree != nil {
		c.a.worktrees.FinishSubagent(c.cfg, *c.tree)
		c.tree = nil
	}
	c.mu.Lock()
	unwinding := c.unwinding
	c.mu.Unlock()
	// Wait for an unwinding timed-out turn before closing the execution and session.
	if unwinding == nil || !c.a.aside(func() {
		select {
		case <-unwinding:
		case <-c.a.ctx.Done():
		}
		c.letGo()
	}) {
		c.letGo()
	}
}

// letGo releases session ownership, clears activity, finishes the execution, and closes the run unless a continue took over.
func (c *child) letGo() {
	defer c.goneOnce.Do(func() { close(c.goneSignal()) })
	own := c.r != nil
	if own {
		c.r.mu.Lock()
		own = c.r.child == c
		c.r.mu.Unlock()
	}
	if own {
		c.a.subagentOf(c.marked, false)
	}
	if err := workers.ClearActivity(context.WithoutCancel(c.a.ctx), c.stream); err != nil {
		log.Debug().Str("subagent", c.id).Err(err).Msg("Failed to clear finished subagent activity")
	}
	c.closeExecution()
	if own {
		c.a.close(c.r, "")
	}
}

// goneSignal returns the lazily initialized channel closed when letGo completes.
func (c *child) goneSignal() chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gone == nil {
		c.gone = make(chan struct{})
	}
	return c.gone
}

// whenGone invokes then immediately or once letGo completes.
func (c *child) whenGone(then func()) {
	gone := c.goneSignal()
	select {
	case <-gone:
		then()
		return
	default:
	}
	if !c.a.aside(func() {
		select {
		case <-gone:
		case <-c.a.ctx.Done():
		}
		then()
	}) {
		then()
	}
}
