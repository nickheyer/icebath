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

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/config"
	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	delegationconfig "github.com/nickheyer/icebath/v2/internal/delegation/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/logs"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentprompt "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/internal/worktrees"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/logx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Source of a subagent's session
	subagentSource = sessions.SourceSubagent
	// How often a running subagent tells the session that delegated what it does, and the beats without progress, idle and inside a tool,
	// after which it is given up as stale
	heartbeatEvery = 30 * time.Second
	staleIdle      = 15
	staleInTool    = 40
	// How long a subagent stopped for going stale gets to hand its real result in
	staleGrace = 2 * time.Second
	// How often the idle limit of a subagent is checked, and the share of it after which the subagent is warned
	livenessPoll   = 5 * time.Second
	timeoutWarning = 0.8
	// Tool calls batched into one progress event of a subagent
	progressBatch = 5
	// Largest image a subagent is handed, read or downloaded
	maxChildImage = 20 << 20
)

// An awake clock counts the time this process ran between looks taken every step. Each look adds at most the step and a second, so a
// process stopped in a debugger or with ctrl+z, or a computer that slept, never counts the stop as time that a subagent spent without
// progress, and a subagent that works on is never given up because its process paused.
type awake struct {
	step time.Duration
	last time.Time
}

func newAwake(step time.Duration) awake {
	return awake{step: step, last: time.Now()}
}

// look returns the time this process ran since the last look, at most the step and a second.
func (w *awake) look(now time.Time) time.Duration {
	ran := min(max(now.Sub(w.last), 0), w.step+time.Second)
	w.last = now
	return ran
}

// blockedTools lists the tools never offered to subagents, except that an orchestrator gets delegate_task back.
var blockedTools = []string{"delegate_task", "clarify", "memory", "send_message", "cronjob"}

// blockedToolsets lists the toolsets never offered to subagents: delegation, unless the subagent orchestrates, and the board.
var blockedToolsets = []string{"delegation", "kanban"}

// The cause a subagent is stopped with when the agent that delegated to it ended its delegation
var errDelegationEnded = errors.New("parent delegation ended")

// A subagent: the session of its own the agent runs a delegated task in, and what its spawn tree knows of it
type child struct {
	a *Agent
	// Its session's run, and the run of the agent that delegated to it
	r      *run
	parent *run
	// Its id in the spawn tree, the id of the subagent that started it, empty under a session's own agent, and the session of that agent
	id, parentID, owner string
	// Levels below the session's own agent, 1 for its children. Leaf or orchestrator
	depth int
	role  string
	// Toolsets its task keeps it to, of those its parent is offered. None for every one a subagent may use
	toolsets []string
	// Tools those toolsets come to as the tools host resolves them, composites among them, by name. nil while its task names none. Tools of
	// the parent's MCP servers are kept besides when the delegation settings say so
	keeps    map[string]bool
	keepsMCP bool
	// Who started it when another than the agent did, such as the extension foo
	by string
	// Call of delegate_task that started it, its task in that call, and the call's tasks
	delegation   string
	index, count int
	goal         string
	place        *placement
	images       []string
	schema       any
	transcript   *transcript
	// Settings of the agent that delegated, which the delegation settings are read from
	cfg *config.Config
	// Surface the session that delegated is shown on, and the chat app it talks in, which the subagent's tools see as theirs
	platform string
	peer     *sessionsv1.Peer
	// Git worktree it works in, nil for none
	tree *worktrees.Tree
	// Background child lease on the parent session's approval queue, nil for sync subagents
	lease *approvals.Lease
	// Id its session was made under, by which its run is marked as held by its task until the task lets it go
	marked string
	// The receipt stream of its execution, which the writes of its session go through: reserved on the stream of the agent that delegated,
	// or an execution of its own for a subagent that runs in the background. Set before its run is made and never changed
	stream *workers.Stream
	// Lets go of the account the subagent holds of its provider
	release func()
	// Risky commands run without asking, otherwise they are refused. Background process news reach the parent
	approve, surface bool
	// What started the turn that delegated to it and the person who asked, as that turn has them until it ends
	origin *turnOrigin
	// What the subagent's system prompt adds to its session's own
	prompt string
	// When it started, and the paths the parent had read by then
	started time.Time
	reads   []string
	// The resumable record of its run (resumable.go), nil until its start is recorded
	durable *durable
	// Closed once its first reply starts or answers, or once its run ends without one: the siblings of its batch that share its prompt cache
	// wait for it (prefixGate)
	first     chan struct{}
	firstOnce sync.Once
	// Closed once a stop of it was asked, whether it ran then or still waited for its turn
	stopped  chan struct{}
	stopOnce sync.Once

	mu sync.Mutex
	// queued or running
	status string
	model  string
	// Tool calls so far, the one running, when it last did anything and what
	tools    int
	tool     string
	last     time.Time
	doing    string
	calls    int
	steering bool
	handed   []handed
	// How the last turn ended: completed, or max_iterations at the step limit
	exit   string
	cancel context.CancelCauseFunc
	// Why a stop of it was asked, nil until one was. A subagent stopped before its task started never starts it, and one stopped between
	// its turns starts no other
	stopping error
	// Why an automatic resume of it was cancelled before its run started, empty for a run that goes ahead. Its run then never starts
	cancelled string
	// Reasoning of the reply streaming now, and the tool names the next progress report lists
	thought strings.Builder
	batch   []string
	// How long it went without progress before the heartbeat gave it up as stale, 0 while it was not
	staleAfter time.Duration
	// Gives the end of a turn its task gave up on that still unwinds, which what it holds waits for. nil while none does
	unwinding <-chan error
	// Closed once what it held is let go (letGo)
	gone     chan struct{}
	goneOnce sync.Once
}

// What a stored subagent session keeps of its subagent: the live transcript of the subagent's work
type delegatedSession struct {
	transcript string
}

// What a stored session says of it as a subagent, empty for a session of its own
func delegatedOf(session *sessionsv1.Session) delegatedSession {
	if session.GetRelation() != sessions.RelationSubagent {
		return delegatedSession{}
	}
	return delegatedSession{transcript: session.GetTranscriptPath()}
}

// Sessions of subagents, every one stored: the first session of each subagent's conversation
func subagentFilter() *sessionsv1.Filter {
	return &sessionsv1.Filter{Relations: []string{sessions.RelationSubagent}, IncludeChildren: true, IncludeHidden: true, IncludeArchived: true,
		IncludeEmpty: true, IncludeOwned: true, IncludePinned: true}
}

// Session the subagent runs in now, the one a compression of its session continued in
func (c *child) session() string { return c.r.sessionID() }

// Run of the session's own agent the subagent's spawn tree hangs from, whose windows show every subagent below it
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

// Step of the subagent as the windows of the session at the top of its tree see it
func (c *child) event(kind string) *agentv1.Subagent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return &agentv1.Subagent{Kind: kind, Id: c.id, ParentId: c.parentID, SessionId: c.session(), DelegationId: c.delegation, Depth: int32(c.depth - 1),
		TaskIndex: int32(c.index), TaskCount: int32(c.count), Goal: strings.TrimSpace(c.goal), Model: c.model, Role: c.role, ToolCount: int32(c.tools),
		Status: c.status, Started: timestamppb.New(c.started), Transcript: c.transcript.path}
}

// Shows the step to the windows of the session at the top of the subagent's tree
func (c *child) publish(event *agentv1.Subagent) {
	top := c.root()
	top.mu.Lock()
	defer top.mu.Unlock()
	top.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Subagent{Subagent: event}})
}

// Notes that the subagent did something, for its liveness and the parent's heartbeat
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

// Text and reasoning the subagent's reply streams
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

// began marks the subagent's first reply as started, which lets the siblings of its batch that wait for its prompt cache go (prefixGate).
// The end of its run marks it too, for a run that ends without a reply
func (c *child) began() {
	c.firstOnce.Do(func() {
		if c.first != nil {
			close(c.first)
		}
	})
}

// One model call of the subagent answered: counted, its reasoning shown and logged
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

// A tool call of the subagent starts: counted, shown by the tool's title and what it works on, logged, and every few calls their titles
// reported together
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
	// The hooks of subagent_progress hear each call as it starts, as do the extensions that follow the subagents of a session, beside the
	// subagent rather than in its way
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

// Reports the titles of the tools the subagent ran together, each with how many times when it ran more than once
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

// A tool call of the subagent returned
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

// Stops the subagent: a turn it runs stops at its next step, its tools asked to cancel, and a subagent that still waits for its turn, for
// a free place or for the prompt cache of its batch, never starts its task. The first reason asked is the one kept. Whether the stop
// reaches it: it runs a turn, or it is still in the spawn tree, queued or between its turns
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

// stopAsked returns why a stop of the subagent was asked, nil while none was
func (c *child) stopAsked() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stopping
}

// What tells the stale verdict and the idle limit that the subagent moved on: its answered calls, the tool it runs and its activity clock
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

// What the subagent's session's tools are told of it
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
		Notify: func(notice tools.Notice) error { return c.a.deliver(c.parent, notice) },
	}
}

// Where the subagent's background process news go: the parent, when the delegation settings let them through, otherwise nowhere
func (c *child) notice(notice tools.Notice) error {
	if c.surface {
		return c.a.deliver(c.parent, notice)
	}
	log.Debug().Str("subagent", c.id).Str("title", notice.Title).
		Msg("Suppressed subagent-owned process notification (delegation.surface_child_process_notifications=false)")
	return nil
}

// Puts the subagent's approval prompts where its parent's go: under the session at the top of its tree, whose yolo and lasting answers hold
// for it as they stand now, on that session's surface and as a run of one query when that session is one. A background subagent that may
// not run risky commands by the settings asks the windows and chats of the session that delegated through its lease; any other is answered
// by the settings. Nobody who watches the subagent's own session answers for it
func (c *child) asks(asking *approvals.Context) {
	top := c.root()
	asking.Session, asking.Source, asking.Finite, asking.Launched = top.sessionID(), c.platform, top.finite.Load(), top.launched.Load()
	asking.Started, asking.Asker = c.origin.now()
	asking.Viewer, asking.Viewing = false, nil
	if !c.approve && c.lease != nil {
		asking.Session, asking.Lease = c.owner, c.lease
		return
	}
	asking.Answer = c.answer
}

// Answers the approval prompts of the subagent's risky commands in place of a user: once when the settings let subagents run them,
// otherwise no, both logged
func (c *child) answer(command, description string) string {
	if c.approve {
		log.Warn().Msgf("Subagent auto-approved dangerous command: %s (%s)", command, description)
		return "once"
	}
	log.Warn().Msgf("Subagent auto-denied dangerous command: %s (%s). Turn on Risky under Subagents in /settings to allow.", command,
		description)
	return "deny"
}

// Tools the subagent is offered of those its parent is: none of the blocked ones, delegate_task back for an orchestrator, and only those the
// toolsets its task keeps it to come to when it names some, with the parent's MCP tools when the delegation settings keep them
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

// Folder the parent works in now: where its commands last ended, otherwise its session's own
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

// What a subagent's system prompt adds: its task's context, the workspace and its project instructions, how to finish, and what an
// orchestrator may do. The project instructions left out where its own prompt already carries them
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

// Token cap of a subagent's compression trigger from delegation.compression_threshold_tokens, which its setting holds at its least, never
// above a cap of the profile's own; 0 for none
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

// Starts the session of a subagent for one task of the batch, ready to run: its session and the execution its writes go through made
// under the agent that delegated (childExecution), its route held, its prompt, settings and tools set. An error refuses the call, and a
// *refusedChild is a subagent the store refused
func (a *Agent) spawn(ctx context.Context, b *batch, t *task, p *placement, writer *transcript) (*child, error) {
	parent := b.parent
	// The subagent is one level below the agent that delegated, as the store counts the reservations in the id of its execution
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
		platform: b.call.Env.Platform, peer: b.call.Env.Peer, approve: b.cfg.GetBool(delegationconfig.SubagentAutoApprove),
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
		} else if c.tree = a.worktrees.Subagent(ctx, workspace, id); c.tree != nil {
			directory = c.tree.Path
			c.goal += c.tree.SubagentNote()
		}
	}
	// A subagent that could not be made leaves nothing behind: its checkout, and once they were made its execution and its session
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
		// The subagent's prompt omits SOUL.md, skills and memory. It reads instruction files when the parent does.
		values[agentconfig.IgnoreRules] = true
		values[agentconfig.SubdirectoryHints] = b.cfg.GetBool(agentconfig.SubdirectoryHints) && !b.cfg.GetBool(agentconfig.IgnoreRules)
	} else {
		// hints.go passes delegated calls past IgnoreRules, so the profile's own rule decides here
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
		// The subagent runs on what its route names, otherwise on the parent's own settings, never on a fallback, a mixture or a model the
		// parent stands on for one reply. It keeps them as its own from the start, as any session keeps what it first ran on
		own, _ := a.sessionValues(a.ownSettings(parent))
		// A subagent's replies go through no mixture, whatever the profile later says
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
		// A backend runs the subagent its own way, on no provider of the profile, which is never looked for
		values[agentconfig.Provider] = ""
	}
	// What the subagent runs on is what it was started with, not a choice of a person, so a row of its session says so. A subagent made of
	// a profile runs on that profile's settings as a new session of it takes them, fixed as it first runs, and any other's are fixed now
	overrides := sessions.Overrides{Base: values, Fixed: !p.viaProfile}
	settings := a.config.In(p.profile).With(overrides.Layer())
	// On the parent's provider the subagent starts on the account the parent is on. On another the provider's choice gives it one. It holds
	// that account from the start, so "Take turns" counts it there at once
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
	// The facts of the subagent's session the owner keeps, which its own writes may repeat but never change, the process it runs in and
	// the limits of its tree
	pid, birth := a.identity()
	claim := workers.ChildClaim{Profile: p.profile, PID: pid, Birth: birth, Principal: authority.PrincipalSubagent.With(parent.sessionID()),
		Subagent: id, Transcript: writer.path, Directory: directory, Provider: name, Account: account, Children: b.limit.children,
		Depth: b.limit.depth}
	if made, stream, err = a.childExecution(ctx, b, claim, model, kept, string(recorded)); err != nil {
		undo()
		return nil, err
	}
	c.stream = stream
	// Marked before its run is made, so no room made for another session and no grace lets go of the run before the task holds it
	c.marked = made
	a.subagentOf(c.marked, true)
	r, err := a.run(made)
	if err != nil {
		undo()
		return nil, err
	}
	// The subagent is held by the window that holds the session that started it
	holder := parent.heldBy()
	// The subagents of one agent share a provider cache scope of their own, so siblings read the prefix their tools and prompt share from
	// one another's cache, and the tree stays out of the parent's
	scope := transport.Sibling(a.cacheScope(ctx, parent))
	r.mu.Lock()
	r.child, r.client, r.provider, r.model, r.effort, r.holder = c, parent.shell(), name, model, effort, holder
	if scope != "" {
		r.scoped = scoping{session: made, scope: scope}
	}
	r.mu.Unlock()
	c.r = r
	// The list of the sessions this process runs shows the subagent with its task and holder from now on
	a.stir()
	c.model = cmp.Or(model, p.fixedModel(parent, a))
	if a.terminal != nil {
		a.terminal.Alias(settings, made, parent.sessionID(), directory)
	}
	a.approvals.Restore(made, a.approvals.Yolo(parent.sessionID()))
	// A subagent follows the project's instruction files exactly when its parent does
	c.prompt = a.childPrompt(ctx, settings, brief, workspace, role, maxDepth, depth, !p.viaProfile && !b.cfg.GetBool(agentconfig.IgnoreRules))
	a.tree.add(c)
	// Guidance the user sent the reply running that its agent has not read yet reaches the new subagent at its first step too
	c.inherit()
	c.publish(c.event("spawn_requested"))
	a.hooks.Fire(context.WithoutCancel(ctx), b.cfg, hooks.SubagentStarted{Parent: hooks.Optional(parent.sessionID()), ParentTurn: hooks.TurnOf(ctx).ID,
		ParentAgent: hooks.Optional(parentID), ChildSession: hooks.Optional(made), ChildAgent: id, Role: role, Goal: t.goal,
		DataUse: hooks.TurnOf(ctx).DataUse})
	return c, nil
}

// childClosing is the code a reservation refuses with while the session of the agent that delegated is closing, upstream's code for an
// owner that takes no new work
const childClosing = "runtime_draining"

// closingChild is what the model reads for a subagent that a closing session refused to start
const closingChild = "This session is closing (exit, /clear, /new or a handoff), so it starts no new subagents."

// unitSeparator joins the execution a background subagent is registered beside and the unit it runs in: the id of its execution is that
// execution, this separator, the unit and a reservation of workers.ChildSeparator, which keeps it out of the reservations of the turn
const unitSeparator = "/unit:"

// refusedChild is a subagent the store refused to reserve, or that a closing session refused to start, which refuses the call as a limit
// of the delegation does. Its reason is what the model and the user read
type refusedChild struct {
	reason string
}

func (e *refusedChild) Error() string { return e.reason }

// childRefusal returns what the model reads for the code a reservation was refused with: the depth limit, the limit on the live subagents
// of one agent, a closing session, and the code itself for any other. depth is the level of the agent that delegated, and claim carries
// the limits the store counted against
func childRefusal(code string, depth int, claim workers.ChildClaim) string {
	switch code {
	case workers.RefusedDepth:
		return depthRefusal(depth, claim.Depth)
	case workers.RefusedCapacity:
		return fmt.Sprintf("The agent that delegated already runs %s, the most delegation.max_concurrent_children allows at once. Wait until "+
			"one finishes before delegating more, or raise delegation.max_concurrent_children in config.yaml.", strs.Count(claim.Children, "subagent"))
	case childClosing:
		return closingChild
	}
	return fmt.Sprintf("The session store refused to start the subagent (%s).", code)
}

// closingFor reports whether the session of the run is closing, so it starts no new subagents: icebath shuts down, or this process let
// the session go.
func (a *Agent) closingFor(r *run) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ctx.Err() != nil || !a.runsHere(r)
}

// childExecution makes the session of a subagent and the execution its writes go through, and returns the session and the stream of the
// execution. A subagent of a call that stays in the turn is reserved on the stream the agent that delegated writes through (reserveChild),
// so the store counts its depth and the live subagents of that agent against the limits of the claim, and the end of that turn ends it. A
// subagent of a call that goes to the background, or of an agent with no turn running, gets an execution of its own (registerChild), which
// the end of the turn leaves running. Either session starts with the model the subagent's route names, empty for none, and the settings
// it runs with, kept as the map the reservation's first write sends and as its JSON text recorded. A closing session refuses either one
// with a *refusedChild. Writes made for the subagent finish even when the call's context ends, so nothing of them is left for a later
// write of the agent's stream to send.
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
		// The reservation is a receipt either way: a refused one commits, and the agent's stream moves past it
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

// reserveChild reserves a subagent under the claim on the stream of the agent that delegated (child.reserve), opens the stream of the
// subagent's execution and sends its first write, the model it starts on and the settings it runs with (session.create, beside the mark
// of the session it was delegated from), and returns its session and its stream. The store refuses a subagent deeper than the claim
// allows, one past the live subagents the claim allows that agent, and one the claim refuses itself: each refusal is a receipt the agent's
// stream moves past, and a *refusedChild here. The secret goes in the reservation and stays with the subagent's stream, which proves the
// execution with the claim of its scope. An execution reserved without a stream to end it ends at once with its session removed
// (endUnopened).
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
			Msg("The stream of a reserved subagent could not be opened, so its execution ends at once")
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

// registerChild makes the session of a subagent that may outlive the turn of the agent that delegated, and registers on it an execution of
// kind child of its own, <root>/unit:<unit>/child:<16 hex>, root being the execution of that agent's running turn or, with no turn
// running, its session. The id holds one reservation more than root, so the subagents it reserves in turn count their depth from it as
// from a reserved subagent, and it lies outside the reservations of root, so the end of the turn leaves it running. It returns the session
// and the stream of the execution, which writes under the live epoch of this process at the generation the new session starts at. An
// execution registered without a stream to end it ends at once with its session removed (endUnopened).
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
			Msg("The stream of a background subagent could not be opened, so its execution ends at once")
		a.endUnopened(ctx, store, workers.Ident{Epoch: record.Epoch, Execution: record.Execution, Session: record.Session,
			Generation: record.Generation, Sequence: record.Sequence + 1})
		return "", nil, err
	}
	return session, stream, nil
}

// endUnopened ends the execution of a subagent whose stream could not be opened, with execution.finish at the place at holds, and then
// removes its session, which never ran. An end the store does not take leaves the execution to the end of the turn that reserved it or to
// the takeover of this process, and its session stays with it, because a store keeps the session of a live execution.
func (a *Agent) endUnopened(ctx context.Context, store sessions.Store, at workers.Ident) {
	if _, err := store.Workers().Persist(ctx, at, workers.OpFinish, json.RawMessage(`{}`)); err != nil {
		log.Warn().Str("session", at.Session).Str("execution", at.Execution).Err(err).
			Msg("Could not end the execution of a subagent whose stream could not be opened, so its session stays")
		return
	}
	a.discard(ctx, at.Session, nil)
}

// created sends the first write of a reserved subagent's stream, the create of its session with the settings it runs with, and returns the
// session and the stream. A create that fails, or that the store answers for another session, ends the execution and removes the session
func (a *Agent) created(ctx context.Context, session string, stream *workers.Stream, create workers.Create) (string, *workers.Stream,
	error) {
	answered, err := workers.CreateSession(ctx, stream, create)
	if err == nil && answered != session {
		err = &fault.StoreError{Kind: fault.ErrPermanent, Text: "The session store set up another session than the subagent's own, so the " +
			"subagent did not start. Check the store with Repair in /storage.", Err: fmt.Errorf("the create of session %s answered %s", session,
			answered)}
	}
	if err != nil {
		a.discard(ctx, session, stream)
		return "", nil, err
	}
	return session, stream, nil
}

// discard removes the session of a subagent that never ran. The execution its stream writes under ends first, because a store keeps the
// session of a live execution: through the stream, or past a write the store refused for good that stands on it (endStopped). A session
// whose execution did not end stays until the end of the turn that reserved it or the takeover of this process ends it. A nil stream is a
// session no execution holds.
func (a *Agent) discard(ctx context.Context, session string, stream *workers.Stream) {
	if stream != nil {
		if err := workers.Finish(ctx, stream); err != nil && !a.endStopped(ctx, stream, err) {
			log.Warn().Str("session", session).Err(err).Msg("Could not end the execution of a subagent that could not start, so its session stays")
			return
		}
	}
	store, err := a.store()
	if err != nil {
		log.Warn().Str("session", session).Err(err).Msg("Could not remove the session for a subagent that could not start")
		return
	}
	if _, err := store.Delete(ctx, session); err != nil {
		log.Warn().Str("session", session).Err(err).Msg("Could not remove the session for a subagent that could not start")
	}
}

// closeExecution ends the subagent's execution once its last write landed: the execution becomes terminal, and the subagents it reserved
// in turn end with it. An execution whose stream holds a write the store refused for good ends all the same (endStopped), so it holds
// neither its session nor a place among the live subagents of the agent that delegated. One whose stream holds any other failure is left
// for the end of the turn that reserved it or the takeover of this process, and one that ended already, because the turn of the agent that
// delegated ended first or a new epoch began, needs nothing more. A subagent is never adopted under a new epoch, so a refusal under an old
// one ends nothing more either.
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
		log.Debug().Str("session", at.Session).Str("execution", at.Execution).Err(err).Msg("A finished subagent's execution had ended already")
	case c.a.endStopped(ctx, c.stream, err):
	default:
		log.Warn().Str("session", at.Session).Str("execution", at.Execution).Err(err).Msg("A finished subagent's execution could not be ended")
	}
}

// endStopped ends the execution of a subagent's stream whose finish was never sent, because a write the store refused for good stands on
// the stream, with execution.finish at the place that write left free (endRefused), and reports whether the end landed. A finish the
// store answered itself, a failure whose outcome is unknown and a store that can't be reached end nothing.
func (a *Agent) endStopped(ctx context.Context, stream *workers.Stream, err error) bool {
	if _, stopped := errors.AsType[*workers.Stopped](err); !stopped {
		return false
	}
	store, failure := a.store()
	return failure == nil && endRefused(ctx, store, stream, false, err)
}

// Model of a route a backend runs its own way, the parent's own when the route names none. For a program that answers, none, which leaves
// the choice to the program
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

// Runs one turn of the subagent's session with the text as its message, stoppable through interrupt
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
	// A stop asked before the turn could be cancelled ends it at once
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
	err = a.turn(ctx, r, queued{text: text, media: media, dataUse: a.floor(r)})
	finish(outcome(ctx, err))
	return err
}

// What one finished turn of the subagent came to: its final answer, its messages and how the turn ended
type turned struct {
	reply    string
	messages []*sessionsv1.Message
	err      error
	stopped  bool
	// How long it went without progress when the stop of the heartbeat's stale verdict ended the turn, 0 for any other end
	staleAfter time.Duration
}

// The subagent's messages and last answer after a turn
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

// Runs the subagent's task to its end: its goal sent with its images, held to its idle limit, its answer checked against its schema and
// turned into its entry. Everything it held let go
func (c *child) execute(ctx context.Context) (e *entry) {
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
		// The parent's stop won over an automatic resume before the run started. The worktree stays the parent's to keep or let go, and the
		// parent is told nothing of a run that never was
		c.tree = nil
		e = failedEntry(c.index, "interrupted", cancelled, 0)
		e.role, e.Route, e.UnstartedAuto = c.role, c.routeReport(), true
		return c.finishFailed(e, c.closeSteering(), cancelled)
	}
	if stop := c.stopAsked(); stop != nil {
		// Stopped while it waited for its turn: its task never starts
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

// The goal as the subagent's first message: its images handed over as they are to a model that sees, otherwise as paths to look at with
// vision_analyze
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

// One image of a task as the model is handed it: a file read, an address fetched through the guarded client, or a data URL decoded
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

// Path on this computer of an image a task names: ~ expanded, and a relative one taken from the folder of the session that delegated
func (c *child) imagePath(ref string) string {
	path := fsx.ExpandHome(ref)
	if !filepath.IsAbs(path) {
		path = filepath.Join(c.parentDirectory(), path)
	}
	return path
}

// Folder of the session that delegated, which a relative image path is read from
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

// heartbeat records in the subagent's session what the subagent does, every beat. A subagent that makes no progress for the idle beats in a
// row is given up as stale: it is stopped and its wait is notified. A paused process skips its beats, so a pause never counts as idle. It
// returns a function that stops the beats and returns once they ended, and a channel that is closed once the subagent is given up.
func (c *child) heartbeat(ctx context.Context) (func(), <-chan struct{}) {
	done, givenUp, ended := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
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
			// The record of the run keeps the folder its commands moved to, so a run that is killed still says where it was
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
			// The subagent's own session says what it does, which the list of the sessions this process runs shows under the session that
			// delegated. That session's own activity, such as an approval it waits on, stays its own
			unknown := sessions.ProvenanceUnknown
			if err := workers.TouchActivity(c.a.ctx, c.stream, workers.Activity{Description: &desc, Provenance: &unknown}); err != nil {
				log.Debug().Str("session", c.session()).Err(err).Msg("Could not record what the subagent does")
			}
		}
	}()
	var once sync.Once
	// The stop waits for the beats to end, so what the subagent does is never recorded after its task is over (cleanup)
	return func() {
		once.Do(func() { close(done) })
		<-ended
	}, givenUp
}

// childTimeout returns a subagent's idle limit. A limit of 0 means no limit.
func childTimeout(settings *config.Config) time.Duration {
	return max(settings.GetDuration(delegationconfig.ChildTimeout), 0)
}

// await runs the subagent's turn and waits for it while it makes progress within its idle limit, warning it once near the limit, until the
// heartbeat gives it up. Only the time this process ran counts toward the limit (awake). It returns the turn's result, the real result when
// the subagent settles within the grace a stale subagent gets, or the failure entry for a subagent that failed, went stale or timed out.
func (c *child) await(ctx context.Context, text string, media []*sessionsv1.Media, givenUp <-chan struct{}) (turned, *entry) {
	limit := childTimeout(c.cfg)
	done := make(chan error, 1)
	stack := make(chan string, 1)
	runCtx, stopRun := context.WithCancelCause(context.WithoutCancel(ctx))
	defer stopRun(nil)
	go func() {
		buf := make([]byte, 64<<10)
		stack <- string(buf[:runtime.Stack(buf, false)])
		var err error
		func() {
			defer func() {
				if p := recover(); p != nil {
					err = fmt.Errorf("%v", p)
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
		// The idle time counts only the time this process ran, so a pause never times the subagent out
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
	late, closed := "", false
	if staleAfter == 0 {
		// Steering closes before the stop, so guidance sent meanwhile lands in the entry or is refused, never lost
		late, closed = c.closeSteering(), true
		c.interrupt("subagent timed out")
	}
	// A subagent given up as stale that settles within the grace, the stop the heartbeat gave it taken, hands in its real result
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
		// It unwound on the stop of the stale verdict rather than one of its parent or a person: its entry says so
		if result.stopped {
			result.staleAfter = staleAfter
		}
		return result, nil
	}
	if !finished {
		// Its turn still unwinds: what it holds is let go once the turn returned (cleanup), so its last writes land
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
		trace := ""
		select {
		case trace = <-stack:
		default:
		}
		if diagnostic = c.diagnose(cause, duration, trace); diagnostic != "" {
			log.Warn().Msgf("Subagent %d 0-API-call timeout, diagnostic written to %s", c.index, diagnostic)
		}
	}
	var reason string
	switch {
	case staleAfter != 0:
		reason = fmt.Sprintf("The subagent stopped making progress after %s, with no activity for %s, so it was given up.",
			strs.Count(calls, "model call"), strs.About(staleAfter))
	case calls == 0:
		reason = fmt.Sprintf("The subagent ran out of time after %s, before its first model call. Building its prompt, finding its account or "+
			"connecting to the provider may be stuck.", strs.About(limit))
	default:
		reason = fmt.Sprintf("The subagent ran out of time after %s and %s, with no progress in that time. A request to the provider or the "+
			"network probably stalled.", strs.About(limit), strs.Count(calls, "model call"))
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
	return turned{}, c.finishFailed(e, late, "Ran out of time after "+strs.About(time.Duration(duration*float64(time.Second)))+".")
}

// Shortest of the plain and exponent forms of a number, as limits are told
func formatG(v float64) string {
	return strings.TrimSuffix(fmt.Sprintf("%g", v), ".0")
}

// Writes what is known of a subagent that timed out before its first model call to the profile's logs: its settings, prompt and tool sizes,
// its activity and the stacks of the process. The path, empty when it could not be written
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
	// The tools the subagent is offered, as its turn builds them
	env := &tools.Env{Cwd: c.cwd(), Config: settings, Platform: c.platform, Peer: c.peer, Delegated: c.delegated()}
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
	buf := make([]byte, 1<<20)
	blocks := strings.Split(strings.TrimSpace(string(buf[:runtime.Stack(buf, true)])), "\n\n")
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

// Reports of subagents that timed out kept in the logs folder of the profile, the newest
const timeoutsKept = 20

// How the final answer held up against the task's schema
type schemaOutcome struct {
	checked bool
	valid   bool
	errors  []string
	retries int
}

// Checks the final answer against the task's schema, giving the subagent one turn to correct it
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
	// The turn that corrects it ends with the agent that delegated, as the task's own turn does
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

// Entry of the finished subagent: how it ended, its answer, what its calls did, what it spent, and how its answer held up against its schema
func (c *child) entry(result turned, schema schemaOutcome, late string) *entry {
	a := c.a
	reply := result.reply
	usable := reply != "" && reply != "(empty)"
	c.mu.Lock()
	exit, calls := c.exit, c.calls
	c.mu.Unlock()
	e := &entry{TaskIndex: c.index, APICalls: calls, Duration: c.elapsed(), Model: c.model, role: c.role}
	// A provider's words in the failure are masked as the session's own failed turn tells them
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
			// The stop of the heartbeat's stale verdict ended it: a timeout, as when it never unwinds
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
		// A refusal of the session store never says when it lifts
		if _, refused := fault.Refused(result.err); e.FailureReason != "" && !refused {
			if delay, ok := resetDelay(result.err); ok {
				e.FailureResetsAt = new(unixSeconds(time.Now().Add(delay)))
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

// routeReport returns what a subagent of a backend routed task ran on: the route its session takes now with the effort and service tier it
// runs at, and whether a fallback stands in. nil for a subagent of a task no backend routed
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

// failureReason returns the word for why a subagent's turn failed, which decides how it may resume: the reason the classifier read of a
// provider's failure, the kind of one no classifier read, the reason that keeps every account of the provider from taking the request,
// and the reason of a refusal of the session store, such as session_busy for an input the session's admission refused while another
// turn of it ran. Empty for any other failure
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

// Last thing the subagent said before it was stopped, the sentinels of a stop left out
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

// Failure tail shared by every way a subagent fails: its complete step shown, a steer it missed noted, its tree settled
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
	return c.finishTree(e)
}

// Settles the subagent's worktree into its entry, then masks the secrets of what the parent reads. A subagent that may be continued keeps
// its tree, which the pin of its record keeps from the sweep until the record expires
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

// The entry with the secrets of what the subagent produced masked for the parent, unless the profile turned that off, and its forced copy
// kept for what goes to disk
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

// Files the reminder of a subagent's writes names, the rest counted
const siblingPaths = 8

// Tells the parent the subagent wrote files the parent had read before it started, so it reads them again before it edits them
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

// Characters of a process's command its line in the subagent's result keeps
const processCommandChars = 200

// Names the background processes the subagent handed over, left running, which its end kills, and finished without reading their results
func (c *child) processes(e *entry) {
	c.mu.Lock()
	e.HandedOff = slices.Clone(c.handed)
	c.mu.Unlock()
	if c.a.terminal == nil {
		return
	}
	settings := c.a.settings(c.r)
	jobs := c.a.terminal.Jobs
	for _, view := range jobs.Views(c.session()) {
		command := strs.Head(childText(c.cfg, view.Command, false), processCommandChars)
		if view.Status == "running" {
			e.Orphaned = append(e.Orphaned, orphan{Process: view.ID, Command: command, Runtime: int(math.RoundToEven(time.Since(view.Started).Seconds()))})
			continue
		}
		if j := jobs.Get(settings, c.session(), view.ID); j != nil && j.Notifies() && !jobs.Consumed(view.ID) {
			e.Unread = append(e.Unread, unread{Process: view.ID, Command: command, Code: view.Code, Tail: unreadTail(childText(c.cfg, view.Tail, false))})
		}
	}
}

// unreadChars is the number of characters at the end of an unread process's output that the parent model gets in the subagent's result,
// which sits in the parent's context. The process tool's log action reads the full output.
const unreadChars = 600

// unreadTail returns the end of an unread process's output within unreadChars. A longer output starts with a note that says how much is
// left out and how to read it.
func unreadTail(output string) string {
	total := utf8.RuneCountInString(output)
	if total <= unreadChars {
		return output
	}
	return fmt.Sprintf("[%d earlier characters not shown. Read the full output with process action=log.]\n...", total-unreadChars) +
		strs.Tail(output, unreadChars)
}

// Shows the subagent's end to the windows with what it spent, read, wrote and last saw, and logs it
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

// Last eight tool results the subagent got, oldest first, each by its tool's title and a line a user reads of it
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
		// The store holds each call as the model wrote it, so what a tool hides is hidden before its subject is shown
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

// gave returns a full text for the user about a call's result: its tool's display when that is one line, a failure's whole error, its
// result when that is one line of plain text, otherwise the call's subject. The call's full result stays in the subagent's session, which
// the spawn tree opens.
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

// Whether a tool result reads as a failure: an error or failed status in its JSON, or a first line that opens like an error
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

// Tool calls of the subagent's messages in order with what their results were, parallel calls paired with results by call id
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

// Keys of the arguments that name what a call acted on
var targetKeys = map[string]bool{"cwd": true, "destination_path": true, "directory": true, "dst": true, "endpoint": true, "file_path": true,
	"new_path": true, "old_path": true, "path": true, "source_path": true, "src": true, "target_path": true, "url": true, "urls": true}

// traceKeys, traceKeyChars, traceTargets and traceTargetLen bound a call's entry in the parent model's tool trace: the argument names
// listed, a name's characters, the targets listed from one argument, and a target's characters. The trace is a summary inside the parent's
// context, so a call with junk arguments can't flood it. A cut ends in "..." or a count for the model, and the subagent's session keeps
// the full arguments.
const (
	traceKeys      = 64
	traceKeyChars  = 128
	traceTargets   = 16
	traceTargetLen = 1024
)

// argumentSummary returns a call's argument names and the paths and addresses it acted on, addresses without their credentials, query or
// fragment, each within the trace bounds.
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
		if !targetKeys[lower] {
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

// boundTarget returns one of a call's targets within the trace bounds and cleaned, with a list's targets past traceTargets counted in a
// last item. A target it can't use gives nil.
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

// cleanup releases everything the subagent held: its place in the spawn tree, its execution, its session with its processes, kernels and
// sandbox ties, and its tree when the task never got to settle it. Its session stays stored, as the subagent's conversation, and no longer
// says what the subagent does, so a list or a window that shows it later never shows work that ended as still going. The execution ends
// before this process lets the session go, as upstream ends a subagent's session with its execution.
func (c *child) cleanup() {
	// Siblings that wait for the prompt cache of a subagent whose run ended without a reply wait no longer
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
	// A turn the task gave up on that still unwinds keeps its session, execution and run until it returned, as upstream closes a timed-out
	// child only once its worker exited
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

// letGo lets go of the session the subagent ran in once no turn of its task runs: its mark, what it said it does, its execution and its
// run. A continue that took its run over since keeps the run and the mark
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
		log.Debug().Str("subagent", c.id).Err(err).Msg("A finished subagent's activity could not be cleared")
	}
	c.closeExecution()
	if own {
		c.a.close(c.r, "")
	}
}

// goneSignal returns the channel closed once the subagent let go of what it held
func (c *child) goneSignal() chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gone == nil {
		c.gone = make(chan struct{})
	}
	return c.gone
}

// whenGone runs then once the subagent let go of what it held: at once, or in the background once a turn its task gave up on returned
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
