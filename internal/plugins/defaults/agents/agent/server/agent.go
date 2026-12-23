package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/delegation"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/memory"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentfailure "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/footer"
	"github.com/lotekrelay/icebath/v2/internal/projects"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/promptcache"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/references"
	runs "github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	sessionsserver "github.com/lotekrelay/icebath/v2/internal/sessions/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tokenizers"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/trajectories"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	slashv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/slash/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/memlock"
	"github.com/lotekrelay/icebath/v2/pkg/rpcerr"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type Agent struct {
	ctx    context.Context
	cancel context.CancelFunc
	// Monotonic user turn counter so prompt caches distinguish turns across runs.
	turns atomic.Int64

	config      *config.Config
	providers   *provider.Registry
	transports  *transport.Registry
	credentials *credentials.Registry
	models      *models.Registry
	tools       *tools.Registry
	sessions    *sessions.Registry
	slash       *slash.Registry
	auxiliary   *auxiliary.Registry
	prompts     *prompt.Registry
	// Evaluates risky commands and stores pending user approval prompts.
	approvals *approvals.Approvals
	// Executes non-interactive runs for /bg.
	runner *runs.Runner
	// Search backends, where a provider's built-in search may override the active backend.
	web *web.Registry
	// Profile skills available for prompt construction and change notifications.
	skills *skills.Registry
	// Semaphore bounding concurrent context compactions across sessions.
	slots chan struct{}
	// accounting bounds how long recording a keep-alive's usage and pricing may take, accountWait when zero (accountTimeout).
	accounting time.Duration
	// abandoning is how long an interrupted tool call or adviser has to finish before it is abandoned, abandonGrace when zero
	// (abandonAfter).
	abandoning time.Duration
	// Clock used by compaction watchdogs and locks (nil uses real time, timing).
	clock agentClock
	// Session shells with sandboxes exposing profile cache paths.
	terminal *terminal.Terminal
	// Profiles already swept for old saved tool results in this process.
	swept map[string]bool
	// Context engines managing model context windows per session.
	contexts *contexts.Contexts
	// Active turns (one per session) and attached client connections.
	life *agentLife
	// Git worktrees isolating subagent checkouts from parent checkouts.
	worktrees *worktrees.Worktrees
	// Named project directory groups (nil if not configured).
	projects *projects.Projects
	// Backends routing delegate_task calls to subagent runners.
	delegation *delegation.Registry
	// Active subagent tree and background delegation delivery state.
	tree  *spawnTree
	async *delegations
	// Cached spawn tree listings indexed by source file (subagents.go).
	listings treeListings
	// Pending retry timers waiting for exhausted provider accounts to reset.
	waits accountWaits
	// Lifecycle hook points invoked during turns for plugins and shell hooks.
	hooks *hooks.Hooks
	// Connected chat gateways providing message attribution (nil until Hears sets it).
	chats *gateway.Registry
	// Live checks of fallback models running now, shared by callers asking for the same chain (fallbackcheck.go).
	fallbackFlights fallbackFlights
	// Records session trajectories at turn end when enabled.
	trajectories *trajectories.Trajectories
	// Token counters per model (nil until Counts sets it).
	tokenizers *tokenizers.Tokenizers
	// Resolves @ references in user messages (nil until Refers sets it).
	references *references.References
	// Resolves user display language from profile or session settings (nil until Speaking sets it).
	speak func(cfg *config.Config, told ...string) *lang.Language
	// Sessions that already ran on_session_finalize, and pending pre_command hooks by session.
	ended    map[string]bool
	commands map[string]*observing
	// Serializes the renewals of each session, so a second one of a session that already ended for a new one is refused.
	renewing keyedLocks
	// Ensures extension method change watching starts once.
	extWatch sync.Once
	// Whether a new session of each profile a client asked about can be answered, for the readiness change signal (readiness.go).
	readied readied
	// Messages sent to a released session before being read, restored when the session restarts.
	left map[string][]queued
	// Observers notified of background agent activity such as measurements (told.go).
	hearing hearing
	// Sessions waiting on a failing provider (ladder.go).
	outages outages
	// Cached per-model image capability checks (attach.go).
	seeing seeing
	// Returns why replies cannot start while icebath is paused (nil until Pausing sets it, pause.go).
	pausing atomic.Pointer[func(profile string) string]
	// Streams tracking sessions active in this process (ongoing.go).
	ongoing ongoing
	// Ensures followTitles and followOwners start once on first session run.
	titling sync.Once
	// Signals owner recheck for sessions active in this process (recheckOwners).
	rechecks chan struct{}

	mu      memlock.Lock
	runs    map[string]*run
	working sync.WaitGroup
	// Tracks in-flight store writes during Close. drained prevents new writes under a.mu.
	closing sync.WaitGroup
	drained bool
	// Pending agent notes delivered on the next reply without starting a turn (reacted.go).
	nextNotes map[string][]string
	// Empty request rows filled per session and escalation state (heals.go).
	heals heals
	// Extension session forks active in this process by ID (forks.go).
	forks forkTable
	// Set once icebath begins to stop, which ends the background wait of every turn an integration started (forks.go, drive.go Halting).
	stopping atomic.Bool
	// Set once a subagent of this process records its start, the one write that leaves a running subagent record owned by this process,
	// which markShutdown marks at Close (resumable.go).
	spawned atomic.Bool
	// Active one-shot calls by profile (oneshot.go).
	oneshots oneShots
	// Pending ends of sessions their last client left, and timers ending sessions whose window vanished (closes.go).
	closes viewerCloses
	// Memory host notified at turn end (nil until Remembers sets it).
	memory *memory.Registry
	// Prompt cache state for active sessions (cache.go, nil if not created by Register).
	cache *promptcache.Host
	// Notified when a reply stops extending the previous prompt cache prefix (cache.go).
	diverging atomic.Pointer[func(Diverged)]
	// Recent events of live runs, replayed to clients that reconnect with a sequence cursor (replay.go).
	sequencer sequencer
	// Attachments staged for the next message of each session (attached.go).
	staging staging
	// Example messages each session started with (prefills.go).
	examples heldPrefills
	// Change signals and reload baselines served to clients (contract.go).
	contract contract
	// Sessions each connected window wrote to, keyed by window ID, for LiveSession.touched (living.go, under a.mu).
	touched map[string]map[string]time.Time
}

// Remembers sets the memory host notified at the end of each turn.
func (a *Agent) Remembers(host *memory.Registry) {
	a.memory = host
}

type run struct {
	// Active session ID, updated when compaction rotates to a new session.
	session atomic.Pointer[string]

	mu memlock.Lock
	// Maps watcher channels to backlogs (non-window watchers are nil and dropped if slow).
	watchers map[chan *agentv1.WatchResponse]*backlog
	// Host that numbers and retains this run's events (nil for read-only runs, which are private to one request), and the run's
	// numbering, guarded by the host's lock (nil until the first event, replay.go).
	sequencer *sequencer
	sequence  *replayRing
	// Size the holding window reported, guarded by r.mu (0 until reported, resize.go).
	columns, rows int
	// Approval prompts whose settlement is already being observed, and the last control revision sent, guarded by r.mu.
	observed  map[string]bool
	controlAt string
	// Serializes reading the control snapshot with publishing it, so an older snapshot never follows a newer one. Acquire before mu.
	controlling sync.Mutex
	// Idempotency keys of the last messages clients sent, oldest first, and what each send came to, guarded by r.mu (server.go).
	sentKeys    []string
	sentAnswers map[string]*sentAnswer
	// What watchers are shown of the run's events: the task list and held-back reply text, guarded by r.mu (shown.go).
	showing showing
	// Serializes changes of the session's edit approval policy with the revision they are checked against, and remembers what the
	// last keyed changes answered so a repeated request gets the same answer (editpolicy.go). Acquire before mu.
	editing policyEdits
	// Folder the session was in when the agent last looked, and whether the user moved it since, which stops the session following its
	// shell into another worktree (workdir.go). Guarded by r.mu.
	dirSeen   string
	dirPinned bool
	// Client holding the session, active surface, and last title sent, guarded by r.mu.
	holder, surface, title string
	// How many times this process put the session on a surface itself (surfaced), guarded by r.mu. A record read from the store says
	// where the session is only while no such move came after the read began (followSurface).
	moves uint64
	// Active provider account seat, reused while account selection permits.
	seat *credentials.Seat
	// Data use labels accumulated by model requests in this run, guarded by r.mu.
	uses []string
	// Serializes transcript writes and watcher registration so replay misses or duplicates nothing. Never acquire with mu.
	writing sync.Mutex
	// Serialized admission ledger writes for this session (admit.go).
	ledger ledger
	// Default admission principal from the last surface input, guarded by r.mu (admit.go).
	principal authority.Principal
	// Reclaimed admission claim for the next resumed turn, guarded by r.mu (enter.go).
	reclaimed *turnClaim
	// Active admission claim settled by the running turn, guarded by r.mu (enter.go).
	claimed *turnClaim
	// Execution receipt stream for the active root turn (nil for resumed turns or if unavailable), guarded by r.mu (enter.go).
	stream *workers.Stream
	// Conversation lease held by the active root turn, guarded by r.mu (enter.go).
	lease *turnLease
	// Execution kind and room member guard for the next turn, guarded by r.mu (enter.go).
	entering turnEntry
	// Execution kind for turns started by a runner command, guarded by r.mu (drive.go).
	worker workers.Kind
	// Deferred cleanup for the previous root turn's execution if its finish write failed, guarded by r.mu (enter.go).
	unfinished func(ctx context.Context) error
	// Whether the session received the initial client shell notice, guarded by mu.
	greeted bool
	// True while an interrupted turn blocks queued admissions until resolved, guarded by r.mu (admit.go).
	awaiting bool
	// Highest message ID emitted to watchers. New notices follow this message.
	shown int64
	// Timestamp when the last workspace checkpoint restoration reached the agent (restored.go).
	restored time.Time
	// Triggers active-session listing refresh.
	stir  func()
	queue []queued
	// Fan-out of subagents the session's replies started since it was last saved, guarded by r.mu (spawntrees.go).
	fanout fanout
	// Queue hold reason and exhausted provider ID (empty when unheld).
	held, heldOn string
	// Monotonic sequence number shared across queued and steering messages.
	seq   int
	again bool
	busy  bool
	// Count of active BusyStop commands temporarily pausing queued turns while waiting for idle (guarded by r.mu).
	pauseQueue int
	// Start time of the active reply.
	began time.Time
	stop  context.CancelFunc
	// External stop reason for agent_loop_stopped and the captured turn state (stopped.go).
	halt      string
	severed   hooks.Turn
	text      strings.Builder
	reasoning strings.Builder
	// Turn step counter, step limit (0 = unlimited), requested model, and response model (turn.go).
	step, steps   int
	asked, served string
	// Active clarify tool questions and settlement channel.
	questions *agentv1.Questions
	settled   chan string
	// Closed when the active question set ends, which wakes a prompt waiting to be shown after it (clarify.go), and nil until one waits.
	freed chan struct{}
	// Why the active question set ended undelivered, told to the model with its answers (stalled.go).
	undelivered string
	// Deliveries of on_session_open for clients that opened the session (sessionopen.go).
	openings sessionOpenings
	// Failed-delegation wakes run in a row while nobody watched the session, reset when someone watches or the user sends
	// something (notes.go). Guarded by r.mu.
	unwatchedWakes int
	// Continuation callback for bare chat commands prompting for arguments (nil for clarify tool questions, picks.go).
	picked func(ctx context.Context, answer string) (string, error)
	// Active profile, provider, model, and reasoning effort.
	profile  string
	provider string
	model    string
	effort   string
	// Session notices including stored history, plus serialized notice persistence.
	notices []notice
	noting  ledger
	// Marks read-only run instances that do not persist notices.
	reading bool
	// Cached session record with preview fallback when the store is unreadable, guarded by r.mu.
	known *sessionsv1.Session
	// Cached conversation start time and last routed provider/model, guarded by r.mu.
	beganAt *timestamppb.Timestamp
	// Non-user start source from approvals.Started (empty for user-initiated turns).
	started string
	// Chat user who initiated the active turn (zero for window or non-chat inputs).
	asker approvals.Asker
	// True when the active turn came from a window while a prompt-capable client is attached.
	viewer bool
	routed routedAs
	// Cached context size measurement and inputs (phases.go).
	sized sizing
	// Source label for the last context size measurement.
	sizedSource string
	// Cached system prompt, rebuilt when inputs change.
	system *system
	// Cached prompt section text such as workspace snapshots.
	kept map[string]string
	// Set when user input arrives mid-reply so long tools yield to the background.
	yield atomic.Bool
	// Attached clients, pending admissions, and release state.
	life runLife
	// Set when a command transfers session ownership to another process.
	released atomic.Bool
	// Session that replaced this one when it was ended for a new session (renew.go), guarded by r.mu.
	renewed string
	// True when released solely for idleness. Later inputs past unkeptSeq transfer to the next run, guarded by r.mu.
	unkept    bool
	unkeptSeq int
	// True for single-query one-shot sessions that wait for background work before closing.
	oneshot bool
	// Marks subagent sessions excluded from per-profile concurrency limits.
	delegated bool
	// True when the sender waits for one turn only (such as AgentService.Run) with no interactive prompt handler.
	finite atomic.Bool
	// True when the sender was launched by an icebath tool rather than a user.
	launched atomic.Bool
	// True while a single-query turn its client sent unattended runs, which approves its prompts (finite.go).
	unattended atomic.Bool
	// Client shell frozen from the first message (nil if omitted).
	client *tools.Client
	// Session-level setting overrides and loaded skills (nil if unset).
	overrides *sessions.Overrides
	skills    []string
	// Per-turn settings and skills requested by a runner caller (nil outside such turns).
	wants *wants
	// Files modified during the active turn for verify-on-stop checks.
	edited []string
	// Unapplied file edits during the active turn for footer reporting (nil outside turns, unmade.go).
	unmade *footer.Record
	// Accumulated model usage since the last persisted assistant message (spent.go).
	owing *sessionsv1.Usage
	// Active fallback chain state (nil when using the primary model).
	failover *failover
	// Cumulative model usage since opening the session.
	spent spent
	// Active /background task count for this session (background.go).
	background int
	// Side questions of this session still being answered (sides.go).
	asking int
	// Model call count at the start of the active turn.
	turnCalls int
	// Output tokens generated at the start of the active turn.
	turnOutput int64
	// Context compaction state.
	cx compaction
	// Pending steering guidance read at the next step.
	steering []*steer
	// Subagent task state (nil for non-subagent sessions).
	child *child
	// Count of subagents launched by a one-shot run.
	spawned int
	// Last reported exhausted account key so each outage is reported once per reset.
	exhausted string
	// Most recent AccountExhausted notice, replayed to newly attached watchers.
	limit *agentv1.AccountExhausted
	// Last model activity label, timestamp, and current wait status text.
	doing   string
	touched time.Time
	wait    string
	// Last activity timestamp persisted to the store, guarded by mu.
	stamped time.Time
	// Turn progress state read by the root liveness watchdog (liveness.go).
	progress progress
	// Pre-stored background result message adopted by the next turn (nil if absent), guarded by r.mu.
	landed *sessionsv1.Message
	// Latest Bot Desktop event line queued for the next message.
	screen string
	// Voice mode route and effort for spoken turns and warning flag.
	voice       *voiceTurn
	warnedVoice bool
	// True if the user interrupted a spoken reply before the next queued message, and the words of it they had heard then.
	cut   bool
	heard string
	// Final reply text for goal evaluation, and whether a watch awaits goal resumption.
	final     string
	goalWatch bool
	// True if the last turn exhausted its step budget and summarized.
	usedUp bool
	// True if the last turn failed, shown in active-session listings until a turn succeeds.
	failed bool
	// Serializes standing goal mutations. Acquire before mu, never under mu.
	goalMu sync.Mutex
	// Active agent mixture state (nil when inactive).
	mix *mixing
	// Callback resolving @ references in mid-turn steering text (nil outside turns).
	referring func(written string) (string, []*sessionsv1.Attachment, error)
	// Last model request and route, reused by side questions to preserve prompt cache.
	sent *sentRequest
	// Provider prompt cache scope state (scope.go).
	scoped scoping
	// Fast-tier service state and rejected models for the active account (speed.go).
	speed speeding
	// Active one-time model pick and saved fallback state (nil if inactive, once.go).
	once *onceTaken
	// True once headers for the active provider call have been processed.
	opened bool
	// Active turn ID, user message row ID, and exit reason (empty or 0 outside turns).
	turnID   string
	turnRow  int64
	turnExit string
	// Chat message the active turn answers and whether nobody's message started it, as told at its start, so a chat that begins
	// to follow the session in the middle of the turn learns them too (chats.go Follow).
	turnAnswers string
	turnUnasked bool
	// Context-overflow state blocking new turns until session rollover and tracking goal retries, guarded by r.mu (outgrown.go).
	outgrown outgrowth
	// Count of user-initiated turns for prompt cache keep-alive budgeting.
	userTurns int64
	// Closed when idle and recreated on markBusy, guarded by r.mu.
	idle chan struct{}
	// Background summary of a session left idle, guarded by r.mu (idle.go).
	idler idling
	// Tool calls and session store fault of the turn that ended last, reported to the runner, guarded by r.mu (tally.go).
	tallied turnTally
	// Provider reason the reply that ended last failed with and when the provider said its limit lifts, zero after a reply that did not
	// fail on a provider error, which a chat's failure notice carries, guarded by r.mu (chatinputs.go). A turn's start leaves it as it
	// is, so a chat follower that reads a failure notice after the next turn began still finds the reason of the reply that failed.
	failedWhy   provider.Reason
	failedUntil time.Time
	// Files finished tool calls made for the person, by call ID, until a chat follower takes them, guarded by r.mu (madefiles.go).
	produced map[string]madeFiles
	// True while the job running now, or the one a starting worker takes first, is a quiet wakeup whose linked chats see only its
	// final reply, guarded by r.mu (chats.go).
	quiet bool
	// Extension cards that arrived while a reply ran, written when it ends, guarded by r.mu (extended.go).
	cards []*sessionsv1.Message
	// Recovery rung state for the active turn (settle.go).
	recovery recoveryState
	// Stream text buffer held back while checking for compaction handoff echo (stream.go).
	hold hold
	// Monotonic token authorizing stream writes so stale retry fragments are dropped (stream.go).
	writer atomic.Uint64
	// Pinned tool definitions for session requests (nil before first request, toolpin.go).
	pin *toolPin
	// Pending plugin activation notes delivered once with the next tool result or message (livenotes.go).
	live []liveNote
	// True when answering a hidden diagnostic turn with watcher output suppressed.
	muted bool
	// Steering guidance that cancels and restarts the active model step (nil if none, redirect.go).
	redirect *redirect
	// Cancels the active model request (nil when idle).
	request context.CancelFunc
	// Extension fork tag attached to usage and cache scopes (empty otherwise).
	forkTag string
	// Active extension forks spawned from this session by ID (forks.go).
	forks map[string]*fork
	// Ends the background wait of a turn an integration started once a person's input reaches the session (forks.go awaitForks),
	// nil while no turn waits.
	unwait context.CancelFunc
	// Latest prompt cache event and cache-break reason, guarded by r.mu (cache.go).
	clock    *promptcache.Event
	diverged string
	// Prompt cache edge guard flag and source session ID for restored clocks, guarded by r.mu (cache.go).
	cacheTurn     bool
	restoredClock string
}

// markBusy updates r.busy and keeps r.idle synchronized, guarded by r.mu.
func (r *run) markBusy(busy bool) {
	r.busy = busy
	running := r.idle != nil
	if running {
		select {
		case <-r.idle:
			running = false
		default:
		}
	}
	switch {
	case busy && !running:
		r.idle = make(chan struct{})
	case !busy && running:
		close(r.idle)
	}
}

// idled returns a channel that is closed when no reply is active.
func (r *run) idled() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.idle == nil {
		// Runs start idle.
		r.idle = make(chan struct{})
		if !r.busy {
			close(r.idle)
		}
	}
	return r.idle
}

// touch records current model request activity and updates child liveness.
func (r *run) touch(doing string) {
	r.mu.Lock()
	r.doing, r.touched = doing, time.Now()
	c := r.child
	r.mu.Unlock()
	r.progress.stamp()
	c.touch(doing)
}

// waiting updates the non-reply wait status text and notifies watchers if the activity they are sent changes.
func (r *run) waiting(text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if text == r.wait {
		return
	}
	shown := r.activityNow()
	r.wait = text
	// Only emit updates when visible activity changes.
	if now := r.activityNow(); now != shown {
		r.publish(activityEvent(now))
	}
}

// activityNow returns the current non-reply activity (compaction or wait), or empty if muted or idle. Requires r.mu.
func (r *run) activityNow() string {
	// Muted turns suppress all activity updates (muted.go).
	if r.muted {
		return ""
	}
	return cmp.Or(r.cx.status, r.wait)
}

// waitsOnUser reports whether the session is waiting for question answers or exhausted-account input. Requires r.mu.
// Pending approval prompts are read separately, never under the agent lock.
func (r *run) waitsOnUser() bool {
	return r.questions != nil || r.heldOn != ""
}

func activityEvent(text string) *agentv1.WatchResponse {
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Activity{Activity: text}}
}

// subagent returns the active child task, or nil if this is not a subagent session.
func (r *run) subagent() *child {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.child
}

// sessionID returns the current session ID for this run.
func (r *run) sessionID() string {
	if id := r.session.Load(); id != nil {
		return *id
	}
	return ""
}

// heldBy returns the holding client ID, or empty if unheld.
func (r *run) heldBy() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.holder
}

// notice is an out-of-band line displayed after the message with ID in after.
type notice struct {
	after int64
	text  string
}

// named matches a slash command word: a slash, then a letter, then letters, digits, underscores, or hyphens.
var named = lazyRegexp(`^/[A-Za-z][A-Za-z0-9_-]*$`)

func echo(line string) string {
	return "`" + strings.ReplaceAll(line, "`", "'") + "`"
}

// refused returns the words of a refusal in the language of ctx: the service's reason, without its code.
func refused(ctx context.Context, err error) string {
	return rpcerr.Reason(ctx, err)
}

// Speaking sets the language resolver used for session user messages.
func (a *Agent) Speaking(speak func(cfg *config.Config, told ...string) *lang.Language) {
	a.speak = speak
}

// speaking attaches the session language to ctx if none is already set. Caller must not hold r.mu.
func (a *Agent) speaking(ctx context.Context, r *run) context.Context {
	if _, ok := lang.Spoken(ctx); ok || a.speak == nil {
		return ctx
	}
	return lang.With(ctx, a.speak(a.ownSettings(r)))
}

// noProvider returns an error indicating profile has no configured provider with name.
func noProvider(profile, name string) error {
	return fmt.Errorf("The profile %s has no provider named %s. /providers adds it, and /model picks another.", profile, name)
}

func (a *Agent) Close() error {
	// Mark running subagents as stopped by shutdown so a subsequent process can resume them.
	a.markShutdown(a.ctx)
	a.mu.Lock()
	a.cancel()
	a.mu.Unlock()
	// Stop cache keep-alives and edge actions before acquiring any locks they use.
	if a.cache != nil {
		a.cache.Close()
	}
	// Leave armed account retry timers persisted for the next process.
	a.waits.mu.Lock()
	for id, armed := range a.waits.timers {
		armed.timer.Stop()
		delete(a.waits.timers, id)
		delete(a.waits.tokens, id)
	}
	a.waits.mu.Unlock()
	a.working.Wait()
	// Drain pending store writes requested during Close before releasing sessions.
	a.mu.Lock()
	a.drained = true
	a.mu.Unlock()
	a.closing.Wait()
	a.shutdown()
	return nil
}

func (a *Agent) Send(ctx context.Context, id, text string) error {
	return a.Message(ctx, id, text, false, false)
}

// Message processes user input as a command, queued turn, steering guidance, or interruption per session settings.
func (a *Agent) Message(ctx context.Context, id, text string, voice, interrupted bool) error {
	return a.message(ctx, id, text, voice, interrupted, nil, "")
}

// message handles input from a surface client with optional local command suggestions.
func (a *Agent) message(ctx context.Context, id, text string, voice, interrupted bool, known []string, surface string) error {
	return a.wrote(ctx, id, writing{text: text, voice: voice, interrupted: interrupted, known: known, surface: surface,
		byline: byline{author: tools.AuthorOf(ctx)}})
}

// writing describes an incoming user message and its delivery options.
type writing struct {
	text string
	// Voice-mode input and whether it interrupted a prior spoken reply, with the words of that reply the user had heard.
	voice, interrupted bool
	cutHeard           string
	// Client-handled command names for typo suggestions (nil if none).
	known []string
	// Client-handled commands appended to /commands output for chat apps (nil for window clients).
	answered []slash.Command
	// Allowed command names if restricted by a chat app (nil if unrestricted).
	commands []string
	// True for chat apps that render questions as interactive choices.
	picks bool
	// Image attachments sent with the message.
	media []*sessionsv1.Media
	// Grace period after reply start during which new input queues instead of interrupting, where 0 disables grace.
	grace time.Duration
	// Chat platform identifier (empty for local windows).
	platform string
	// Forces queuing behind an active reply regardless of mode.
	waits bool
	// Sent by an integration rather than typed by a person, so its turn lets the session's running background work finish instead of
	// cancelling it (forks.go awaitForks).
	injected bool
	// Optional completion ticket notified when the turn finishes.
	turn *ticket
	// Source surface such as a client kind, a chat app, or acp (empty for internal callers).
	surface string
	// The surface the target of a quick command claims the session for, where the quick command, which claims nothing itself, came
	// from (quick.go). Empty for every other input, which claims the session for surface.
	claims string
	// Display text with long pastes folded into chips (empty if unchanged).
	chipped string
	// Chat user who started the turn (zero for windows or other sources).
	asker approvals.Asker
	// What the chat sender may do to the session as a whole (zero for every other source).
	stand standing
	// Idempotency key of a client send (empty for input that is never retried).
	request string
	// Where a slash command's answer goes instead of the session's notices (nil posts it as a notice, dispatched.go).
	outcome *commandOutcome
	// When true with outcome set, also posts the command output as a session notice.
	notify bool
	// Caller-provided working folder override for command execution (empty uses the session directory).
	folder string
	// Receives a caller-scoped UI action emitted by a slash command (never broadcast to WatchResponse).
	uiAction **slashv1.UiAction
	// Re-verifies session write ownership when a pre_command hook rewrites a read-only command into a mutating one.
	verifyWrite func(context.Context) (*run, error)
	// True for the target a quick command expands to, and for a command a chat sender scheduled, which the chat app never checked
	// against the sender's command permissions.
	derived bool
	// Chat app platform used to evaluate scheduled commands even when a local window holds the session (empty for other sources).
	app string
	// Author attribution and original chat text metadata (zero if unset).
	byline
}

// answerTo is where a slash command's answer goes: the caller's outcome and UI action, whether the answer is also posted as a notice,
// and the folder and client commands the command runs with (writing.outcome, uiAction, notify, folder and known).
type answerTo struct {
	outcome  *commandOutcome
	uiAction **slashv1.UiAction
	notify   bool
	folder   string
	known    []string
}

// takeUp updates the session's active surface when input arrives from a new non-empty surface.
func (a *Agent) takeUp(ctx context.Context, r *run, surface string) error {
	if surface = strings.ToLower(strings.TrimSpace(surface)); surface == "" {
		return nil
	}
	store, err := a.store()
	if err != nil {
		return err
	}
	session, err := store.Get(ctx, r.sessionID())
	if err != nil {
		return err
	}
	if platformOf(session) != surface {
		if err := store.Update(ctx, r.sessionID(), sessions.Change{Surface: &surface}); err != nil {
			return err
		}
	}
	a.surfaced(r, surface)
	return nil
}

// claiming is the claim a command that changes the session makes for the surface it came from (wroteRun). It is made once, at the
// one point the command is known to run. A command makes it as it starts, after the last check that could refuse it (commanded). A
// skill, which refuses itself as it loads when it is turned off where it was sent, makes it as it submits what it loaded (submit). A
// quick command makes it as it runs, unless it runs as one that stands for another command, which makes a claim of its own (quick).
type claiming struct {
	run     *run
	surface string
	once    sync.Once
	err     error
}

// claimFailed is a store failure claiming the session for a command, a message or a mistyped command posted to the session. It fails
// the input, never as a command's own refusal, and never as the refusal of a quick command that stands for the command or the text it
// failed (wroteRun). It unwraps to the store's error.
type claimFailed struct {
	err error
}

func (c *claimFailed) Error() string { return c.err.Error() }

func (c *claimFailed) Unwrap() error { return c.err }

// claim makes the claim of the command running in ctx (claiming), once. It does nothing for a command that claims nothing and for work
// that is no command's.
func (a *Agent) claim(ctx context.Context) error {
	by, _ := ctx.Value(sentByKey{}).(sentBy)
	c := by.claims
	if c == nil {
		return nil
	}
	c.once.Do(func() {
		if err := a.takeUp(ctx, c.run, c.surface); err != nil {
			c.err = &claimFailed{err: err}
		}
	})
	return c.err
}

// surfaced updates the active surface and clears window ownership when a non-window surface takes over. It is this process's own
// move of the session (takeUp), and counts as one also when the session was on surface already, so a record of the session read
// before it never puts the session back where the record says it was (followSurface).
func (a *Agent) surfaced(r *run, surface string) {
	r.mu.Lock()
	r.moves++
	changed := r.putOn(surface)
	r.mu.Unlock()
	if changed {
		a.stir()
	}
}

// followSurface takes the surface the store holds for the session into the run, as a move another process made, such as a chat app's
// handover, reaches this one. moves and on are the run's count of its own moves and its surface from before the record was read: the
// record is read outside the run's lock, so this process may have moved the session itself meanwhile (takeUp, continueInbox). The
// record is older than that move then and is left alone, or it would put the session back on the surface it just left and take it
// from the window that just claimed it. The move wrote the store, and that change comes here with the record as it now is.
func (a *Agent) followSurface(r *run, surface string, moves uint64, on string) {
	r.mu.Lock()
	changed := r.moves == moves && r.surface == on && r.putOn(surface)
	r.mu.Unlock()
	if changed {
		a.stir()
	}
}

// putOn puts the run on surface and reports whether that changed where it is. A surface no window comes back to takes the session
// from the window that held it. r.mu is held.
func (r *run) putOn(surface string) bool {
	if r.surface == surface {
		return false
	}
	r.surface = surface
	if !leftBehind(surface) {
		r.holder = ""
	}
	return true
}

// wrote routes incoming user input to slash commands, queuing, steering, or interruption, updating the optional ticket on turn start.
func (a *Agent) wrote(ctx context.Context, id string, message writing) error {
	r, err := a.run(id)
	if err != nil {
		return err
	}
	_, err = a.wroteRun(ctx, r, message)
	return err
}

// commandRestriction returns the refusal of a call of command with argument in cwd that caller may not send, by the one rule that also
// decides what the caller is listed (slash.Command.RefusesCall): the command's own rules, and its rules for the verb the argument
// starts with. A skill is checked where it loads.
func commandRestriction(settings *config.Config, command slash.Command, caller slash.Caller, cwd, argument string) error {
	if command.Skill {
		return nil
	}
	if why := command.RefusesCall(settings, caller, cwd, argument); why != "" {
		return errors.New(why)
	}
	return nil
}

// stopForCommand stops any active reply on r and waits for the run to become idle without holding r.mu.
// The returned release function resumes queued turns after the command completes.
func (a *Agent) stopForCommand(ctx context.Context, r *run) (func(), error) {
	r.mu.Lock()
	if !r.busy {
		r.mu.Unlock()
		return nil, nil
	}
	r.pauseQueue++
	r.mu.Unlock()
	release := func() {
		r.mu.Lock()
		r.pauseQueue--
		needKick := r.pauseQueue == 0 && !r.busy && r.ready()
		r.mu.Unlock()
		if needKick && a.holds(r) {
			r.mu.Lock()
			_ = a.kick(r)
			r.mu.Unlock()
		}
	}
	if _, err := a.stopRun(r, ""); err != nil {
		release()
		return nil, err
	}
	select {
	case <-r.idled():
		return release, nil
	case <-ctx.Done():
		release()
		return nil, ctx.Err()
	case <-a.ctx.Done():
		release()
		return nil, connect.NewError(connect.CodeUnavailable, "icebath is shutting down.")
	}
}

// wroteRun routes incoming user input on r to slash commands, queuing, steering, or interruption, returning the effective run.
func (a *Agent) wroteRun(ctx context.Context, r *run, message writing) (*run, error) {
	// The request language takes precedence over the session language.
	ctx = a.speaking(ctx, r)
	// Unverified callers carry a guard reason so commands they send cannot relax protections.
	if message.stand.guarded == "" {
		message.stand.guarded = server.Held(ctx)
	}
	text := strings.TrimSpace(message.text)
	if text == "" {
		return r, connect.NewError(connect.CodeInvalidArgument, "Your message is empty. Type something to send.")
	}
	line, _, _ := strings.Cut(text, "\n")
	word, _, _ := slash.Split(line)
	// The surface this input claims the session for: where it was sent from, or for the target of a quick command, where the quick
	// command came from.
	claim := cmp.Or(message.surface, message.claims)
	// Run commands using session settings merged with caller per-turn wants, excluding unrelated turn wants.
	settings := a.settingsWith(r, wantsOf(ctx))
	if command, argument, ok := a.slash.Command(settings, text); ok {
		// Nested commands (such as a /retry replay) inherit the outer command's restrictions and chat platform
		// so they cannot access anything the outer sender was not permitted to run.
		outer, _ := ctx.Value(sentByKey{}).(sentBy)
		if outer.derived || outer.commands != nil {
			message.derived = true
			if message.commands == nil {
				message.commands = outer.commands
			}
		}
		message.app = cmp.Or(message.app, outer.app)
		// Invoke pre_command hooks before executing the command. They are told the command came from where it was sent, as the command
		// itself is judged, and never only from the surface the session was used on last: a command claims the session for its surface
		// once the hooks let it run, so one they block changes nothing.
		done, verdict := a.precommand(ctx, r.sessionID(), cmp.Or(message.app, surface.Normalize(message.surface)), command.Name,
			strings.ToLower(strings.TrimPrefix(word, "/")), argument)
		if done != nil {
			select {
			case <-done:
			case <-ctx.Done():
				return r, ctx.Err()
			}
		}
		// A command the chat app did not admit by name is checked against the sender's command permissions before it runs: the target of
		// a quick command, and the command a hook rewrote the typed one into.
		indirect := message.derived
		switch verdict.Action {
		case hooks.Block, hooks.Handled:
			note := verdict.Said(command.Name)
			if message.outcome != nil {
				message.outcome.blocked(command.Name, argument, note)
				if message.notify && !r.reading && note != "" {
					a.postAnswer(r, line, note, false)
				}
				return r, nil
			}
			if note != "" && !r.reading {
				a.postAnswer(r, line, note, false)
			}
			return r, nil
		case hooks.Rewrite:
			if command, argument, ok = a.slash.Command(settings, strings.TrimSpace("/"+verdict.Command+" "+verdict.Args)); !ok {
				// Omit project commands from suggestions if the session directory cannot be read.
				folder, _ := a.sessionDir(ctx, r)
				unknown := a.unknownCommand(settings, folder, "/"+verdict.Command, message.known)
				if message.outcome != nil {
					message.outcome.unknown(unknown)
					if message.notify && !r.reading && unknown != "" {
						a.postAnswer(r, line, unknown, true)
					}
					return r, nil
				}
				if !r.reading {
					a.postAnswer(r, line, unknown, true)
				}
				return r, nil
			}
			indirect = true
			// Re-verify write access when a pre_command hook rewrites a read-only command into a mutating one.
			if !command.ReadOnly {
				if message.verifyWrite != nil {
					gated, err := message.verifyWrite(ctx)
					if err != nil {
						return r, err
					}
					r = gated
					settings = a.settingsWith(r, wantsOf(ctx))
				} else if server.WindowID(ctx) != "" {
					if err := a.writable(ctx, r.sessionID()); err != nil {
						return r, err
					}
				}
			}
		}
		store, err := a.store()
		if err != nil {
			return r, err
		}
		id := r.sessionID()
		session, err := store.Get(ctx, id)
		if err != nil {
			return r, err
		}
		cwd := cmp.Or(message.folder, session.GetDirectory())
		platform := cmp.Or(message.app, surface.Normalize(message.surface), platformOf(session))
		client := a.caller(ctx, platform)
		call := &slash.Call{SessionID: id, Argument: argument, Cwd: cwd, Platform: platform, Client: client,
			Config: settings, Commands: message.commands, Answered: message.answered}
		// What refuses a command is checked before anything it does, so a refused command neither stops a running reply nor claims the
		// session: a command not offered to this client, and one the checks every command gets refuse (commandRefusal).
		refusal := commandRestriction(settings, command, call.From(ctx), cwd, argument)
		if refusal == nil {
			refusal = a.commandRefusal(r, command, call, indirect)
		}
		// A command that changes the session claims it for the surface it came from, as a message does: at the one point the command
		// is known to run (claiming), so one a hook blocked, one refused to this client or sender, or one a reply began ahead of never
		// claims it. A read-only command claims nothing, and neither does a detached view of the session or input that names no
		// surface. A quick command makes the claim itself as it runs, by the kind it runs as (quick): one that stands for another
		// leaves the claim to that command, which runs in its place and claims the session as it would have if it had been typed.
		var claims *claiming
		if !command.ReadOnly && !r.reading && strings.TrimSpace(claim) != "" {
			claims = &claiming{run: r, surface: claim}
		}
		// The command's prompts are asked on the surface the session is on as it runs: the surface it claims the session for. For a
		// quick command that stands for another that is the surface that command claims it for, where the hooks of that command,
		// which run as part of the quick command, ask what they ask.
		source := surfaceOf(session)
		if claims != nil {
			source = strings.ToLower(strings.TrimSpace(claim))
		}
		// Bind session approvals in case a skill command installs missing dependencies.
		consent := &tools.Env{Cwd: cwd, Config: settings, Platform: platform}
		// A client's command runs its prompts under the single-query flags it was sent with (finite.go).
		finite, launched, approved := r.consenting(message.flags, settings)
		a.approvals.Bind(consent, approvals.Context{Session: id, Config: approved, Source: source, Finite: finite,
			Launched: launched})
		ctx = packages.WithConsent(ctx, tools.ConsentOf(consent))
		// A command run from inside another one, such as the target of a quick command, keeps the standing of the chat sender who
		// started the outer one, and the window the outer one came from.
		stand := message.stand
		if !stand.chat && outer.stand.chat {
			stand = outer.stand
		}
		ctx = context.WithValue(ctx, sentByKey{}, sentBy{asker: message.asker, author: message.author, platform: message.platform,
			window: !message.picks && message.surface != "" || message.derived && outer.window, stand: stand, picks: message.picks,
			commands: message.commands, derived: message.derived, app: message.app, surface: claim, claims: claims,
			answer: answerTo{outcome: message.outcome, uiAction: message.uiAction, notify: message.notify, folder: message.folder,
				known: message.known}, finite: finite, launched: launched})
		// A chat sender rides with the command, so a loop or heartbeat it sets records who set it and stops when they lose access.
		ctx = tools.WithAuthor(ctx, message.author)
		// Propagates the sender's guard reason so any protection-relaxing command in any plugin applies the same restriction (heldBack, tools.GuardOf).
		ctx = tools.WithGuard(ctx, stand.guarded)
		var note string
		if err = refusal; err == nil {
			if command.Policy() == slash.BusyStop && !r.reading {
				releaseQueue, stopErr := a.stopForCommand(ctx, r)
				if stopErr != nil {
					return r, stopErr
				}
				if releaseQueue != nil {
					defer releaseQueue()
				}
			}
			note, err = a.commanded(ctx, r, command, call, indirect)
		}
		// A store failure claiming the session fails the input, as it fails a message. It is passed on as it is, so a quick command whose
		// target it failed fails its own input too, as the target would have if it had been typed.
		if failed := (*claimFailed)(nil); errors.As(err, &failed) {
			return r, err
		}
		if err == nil && call.UiAction != nil && message.uiAction != nil {
			*message.uiAction = call.UiAction.Proto()
		}
		if err != nil {
			note = refused(ctx, err)
		}
		// A caller that asked for the answer takes it, and notices are posted only when notify is set. The target of a quick command
		// already answered in its place when it ran (quick.go), and that answer stands.
		if message.outcome != nil {
			if message.outcome.outcome == "" {
				message.outcome.ran(command.Name, argument, note, err != nil)
			}
			if !message.notify {
				note = ""
			}
		}
		if note != "" && !r.reading {
			a.postAnswer(r, line, note, err != nil)
		}
		// The session is released if a handoff command transferred ownership.
		if !r.reading && r.released.Swap(false) {
			a.close(r, "")
		}
		return r, nil
	}
	if named().MatchString(word) && !a.editorText(ctx, r, settings, word, message) {
		// Omit project commands from suggestions if the session directory cannot be read.
		folder, _ := a.sessionDir(ctx, r)
		unknown := a.unknownCommand(settings, folder, word, message.known)
		if message.outcome != nil {
			message.outcome.unknown(unknown)
			if message.notify && !r.reading && unknown != "" {
				a.postAnswer(r, line, unknown, true)
			}
			return r, nil
		}
		// A mistyped command posted to the session claims it as a message does, and fails the same way when the store cannot record the
		// claim, also when a quick command stands for it (claimFailed).
		if !r.reading {
			if err := a.takeUp(ctx, r, claim); err != nil {
				return r, &claimFailed{err: err}
			}
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		// Preserve spoken-reply interruption flag across mistyped commands.
		r.cutBy(message)
		a.answered(r, line, unknown, true)
		return r, nil
	}
	// A message claims the session for the surface it came from. A store failure doing so fails the input, and is marked as one
	// (claimFailed), so a quick command that stands for text for the model fails its own input too, never answering the failure as its
	// own refusal.
	if err := a.takeUp(ctx, r, claim); err != nil {
		return r, &claimFailed{err: err}
	}
	// Return unsent if an interactive client targets a session missing a model.
	if surface.IsInteractive(message.surface) {
		if why := a.modelless(r, settings); why != "" {
			return r, connect.NewError(connect.CodeFailedPrecondition, why).WithDetail(&connect.ErrorDetail{Type: agentconfig.NeedsModel})
		}
		// An error is returned if the configured provider is unready, signed out, or rate-limited.
		if refusal := a.unready(ctx, r, settings); refusal != nil {
			return r, refusal
		}
	}
	// A chat message the session already holds under its platform ID was taken by its first delivery, such as one delivered again after
	// a restart lost the acknowledgement: it runs nothing again, even when this copy reads differently because its voice note was
	// transcribed again or its chat context was read again. Only another client's request ID compares its content (a mismatch refuses).
	if message.picks && message.request != "" {
		if principal := a.principalFor(message); principal != "" && a.retaken(ctx, r, principal, message.request) {
			return r, errRetried
		}
	}
	// Check for interrupted turns blocking the session before acquiring r.mu.
	block := a.blocked(ctx, r)
	r.mu.Lock()
	// Preserve spoken-reply interruption flag across refusals.
	r.cutBy(message)
	// The last surface principal is tracked for subsequent admissions.
	if principal := a.principalFor(message); principal != "" {
		r.principal = principal
	}
	if block != nil {
		a.answered(r, line, refused(ctx, block), true)
		r.mu.Unlock()
		return r, nil
	}
	// Route input according to session busy-input settings.
	mode := agentconfig.BusyQueue
	if r.busy {
		mode = a.busyMode(r, message.picks)
		// Queue messages marked waits or arriving within the interrupt grace period.
		if message.waits || mode == agentconfig.BusyInterrupt && message.grace > 0 && time.Since(r.began) <= message.grace {
			mode = agentconfig.BusyQueue
		}
	}
	// Only a plain message joins a running reply: images, a hidden send and a live voice delegation each need a turn of their own.
	plain := len(message.media) == 0 && !message.unshown && !message.live
	// A joining message is admitted under its request without waiting, so a client's repeat the session already holds is found in the
	// ledger first and joins nothing (the queue path learns it from its own admission below, and a chat message was looked up above).
	joining := message.byline
	joining.request = message.request
	if plain && message.request != "" && !message.picks && (mode == agentconfig.BusySteer || mode == agentconfig.BusyInterrupt) {
		principal := a.principalOf(r)
		r.mu.Unlock()
		if a.retaken(ctx, r, principal, message.request) {
			return r, errRetried
		}
		r.mu.Lock()
	}
	if mode == agentconfig.BusySteer && plain {
		r.mu.Unlock()
		if a.steerAll(ctx, r, text, message.voice, message.platform, message.asker.ID, joining) {
			r.mu.Lock()
			defer r.mu.Unlock()
			a.noteTaken(r, agentv1.NoticeKind_NOTICE_KIND_STEERED, text)
			return r, nil
		}
		// The reply ended concurrently, so fall through to start the next turn.
		r.mu.Lock()
	}
	// BusyInterrupt redirects the active model step rather than dropping the reply unless no redirection is accepted.
	if mode == agentconfig.BusyInterrupt && plain {
		r.mu.Unlock()
		if a.redirect(ctx, r, text, message.voice, message.platform, message.asker.ID, joining) {
			return r, nil
		}
		r.mu.Lock()
	}
	r.release()
	// Deduplicate identical waiting notices already in the queue.
	if message.waits && len(message.media) == 0 && slices.ContainsFunc(r.queue, func(q queued) bool { return q.mine() && q.text == text && len(q.media) == 0 }) {
		defer r.mu.Unlock()
		return r, a.kick(r)
	}
	principal := a.principalOf(r)
	// The barge-in mark and the voice mode belong to this message's turn and are committed with its admission (turnsurface.go).
	r.takeCut(&message)
	r.mu.Unlock()
	// Admit outside r.mu so ledger refusals surface to the user, queuing anyway if the store is unreachable.
	admission, created, err := a.admitted(r, principal, message.request, text, nil, nil, message.byline)
	var said string
	switch {
	case err != nil && refusedFor(err):
		said = a.turnRefusal(ctx, r, err).Error()
		r.ledger.forget(admission)
	case err != nil:
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not record session message")
	case message.request != "" && !created:
		// The ledger already holds this request from before a restart, so the first attempt was taken and this one queues nothing.
		r.ledger.forget(admission)
		r.mu.Lock()
		r.giveCut(message)
		r.mu.Unlock()
		return r, errRetried
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if said != "" {
		r.giveCut(message)
		a.answered(r, line, said, true)
		return r, nil
	}
	q := queued{text: text, voice: message.voice, waiting: message.injected}
	q.media, q.platform, q.ticket, q.chipped, q.asker = message.media, message.platform, message.turn, message.chipped, message.asker
	// Apply turn author attribution and original chat display text.
	q.byline = message.byline
	q.hidden = q.hidden || message.unshown
	q = q.bargedIn().voiced()
	q.display = cmp.Or(message.written, q.display)
	q.viewer = !message.picks && message.surface != "" && len(r.life.clients) > 0
	// A window that does not handle approvals cannot answer an approval prompt (greeting.go).
	q.viewer = q.viewer && a.answerable(r, server.RequestApproval)
	r.push(q.admitted(admission))
	r.publishQueue()
	if !r.busy {
		return r, a.kick(r)
	}
	r.yield.Store(true)
	if mode == agentconfig.BusyInterrupt && r.halts(hooks.StopInterrupted) {
		a.noteTaken(r, agentv1.NoticeKind_NOTICE_KIND_STOPPING, "")
		return r, nil
	}
	a.noteTaken(r, agentv1.NoticeKind_NOTICE_KIND_QUEUED, "")
	return r, nil
}

// Stop interrupts the active reply in this process, or returns an Elsewhere error if another live process owns it.
func (a *Agent) Stop(id string) error {
	_, err := a.StopTurn(id, "")
	return err
}

// StopTurn stops the reply running in session id and returns the ID of the turn it stopped, empty when none was running. With turn
// set it stops only that turn: a reply that already ended, or a later turn that started meanwhile, is refused, so a stop sent for one
// reply never ends the next.
func (a *Agent) StopTurn(id, turn string) (string, error) {
	r := a.serving(a.ctx, id)
	if r == nil {
		return "", a.elsewhere(id)
	}
	return a.stopRun(r, turn)
}

// stopRun stops the active reply on r and returns the stopped turn ID, or "" if idle. When turn is set, only that turn is stopped.
func (a *Agent) stopRun(r *run, turn string) (string, error) {
	r.mu.Lock()
	current := r.turnID
	if turn != "" && turn != current {
		r.mu.Unlock()
		return "", connect.NewError(connect.CodeFailedPrecondition, "That reply already ended, so nothing was stopped.")
	}
	r.halts(hooks.StopAsked)
	r.mu.Unlock()
	// Propagate stop to active extension forks and subagents.
	a.stopForks(r)
	return current, nil
}

// here returns the active run for id in this process, or nil if absent.
func (a *Agent) here(id string) *run {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.runs[id]
}

// elsewhere returns an Elsewhere error if another live process owns session id, or nil otherwise.
func (a *Agent) elsewhere(id string) error {
	store, err := a.store()
	if err != nil {
		return err
	}
	session, err := store.Get(a.ctx, id)
	if err != nil {
		return err
	}
	owner := session.GetOwner()
	if owner == nil || owner.GetHere() {
		return nil
	}
	process := running.Process{Key: owner.GetProcess(), PID: int(owner.GetPid()), Purpose: owner.GetPurpose(), Host: owner.GetHost()}
	if owner.GetSince() != nil {
		process.Started = owner.GetSince().AsTime()
	}
	return &sessions.Elsewhere{Session: id, Owner: process}
}

// Watch streams session state and events to an in-process caller until the caller or server shuts down.
func (a *Agent) Watch(ctx context.Context, id, client string, deliver func(*agentv1.WatchResponse) error) error {
	store, err := a.store()
	if err != nil {
		return err
	}
	session, err := store.Get(ctx, id)
	if err != nil {
		return err
	}
	return a.watchSession(ctx, session, client, true, replayCursor{}, deliver)
}

// watchSession streams active run events or stored state to a client, activating unowned sessions of interactive clients when scoped.
// A cursor the run still covers continues the stream after it, and any other cursor gets the full session again.
func (a *Agent) watchSession(ctx context.Context, session *sessionsv1.Session, client string, scoped bool, from replayCursor,
	deliver func(*agentv1.WatchResponse) error) error {
	// Set when the store failed to say where a compaction continued the session: the stream opens on the session asked for and the
	// view asks the store again.
	unfollowed := false
	if session.GetEndReason() == sessions.EndCompression {
		store, err := a.store()
		if err != nil {
			return err
		}
		// A continuation the connection may not follow leaves the stream on the session it asked for.
		next, _, err := sessionTipInProfile(ctx, store, session)
		if unfollowed = err != nil; unfollowed {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Warn().Str("session", session.GetId()).Err(err).Msg("Could not resolve compacted session continuation, watching stored session and retrying")
		} else if tip := next.GetId(); tip != session.GetId() {
			server.RetargetView(ctx, next.GetProfile(), tip)
			if err := deliver(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Continued{Continued: tip}}); err != nil {
				return err
			}
			session = next
		}
	}
	r, made := a.here(session.GetId()), false
	if r == nil && scoped {
		r, made = a.shown(session, client)
	}
	if r != nil {
		err := a.watch(ctx, r, client, 0, 0, from, deliver)
		switch {
		case made && connect.CodeOf(err) == connect.CodeResourceExhausted:
			// A newly created run is released immediately if client attachment hits the limit.
			a.closeIdle(r)
		case !errors.Is(err, errUnwatched):
			return err
		}
	}
	return a.view(ctx, session, client, scoped, unfollowed, deliver)
}

// shown activates an unowned, non-ended session of an interactive client for a watching client and restores its holder.
func (a *Agent) shown(session *sessionsv1.Session, client string) (*run, bool) {
	owner := session.GetOwner()
	switch {
	case client == "", session.GetEnded() != nil, session.GetRelation() == sessions.RelationSubagent, !leftBehind(surfaceOf(session)),
		owner != nil && !owner.GetHere():
		return nil, false
	}
	store, err := a.store()
	if err != nil {
		return nil, false
	}
	r, made, err := a.take(store, session)
	if err != nil {
		log.Debug().Str("session", session.GetId()).Err(err).Msg("Could not activate shown session for client")
		return nil, false
	}
	if made && client != "" {
		// The previous window keeps ownership while connected or able to reconnect (claimed). Otherwise, a watching window takes over.
		r.mu.Lock()
		if r.holder == "" && !a.claimed(r.life.gone, client) && leftBehind(r.surface) && !r.delegated {
			r.holder, r.life.gone = client, ""
		}
		r.mu.Unlock()
	}
	return r, made
}

// errUnwatched indicates the run was released before the watcher attached.
var errUnwatched = errors.New("the session was released before the window could attach to it")

// watch streams session state, messages past after, and live updates, buffering events in a backlog for slow clients. The stream
// opens with a Cursor event. When the run still retains every event after from, the stream continues there and no snapshot is sent.
func (a *Agent) watch(ctx context.Context, r *run, client string, after int64, noted int, from replayCursor,
	deliver func(*agentv1.WatchResponse) error) error {
	// State includes whether the session uses the client's active profile and whether the client may write.
	window := ""
	if settings, err := server.Profile(ctx, a.config, ""); err == nil {
		window = settings.Profile()
	}
	own := server.Own(ctx)
	server.RetargetView(ctx, r.profileName(), r.sessionID())
	send := func(event *agentv1.WatchResponse) error {
		if continued := event.GetContinued(); continued != "" {
			server.RetargetView(ctx, r.profileName(), continued)
		}
		if state := event.GetState(); state != nil {
			event = proto.Clone(event).(*agentv1.WatchResponse)
			state = event.GetState()
			state.ProfileInUse = state.GetProfile() == window
			activeID := r.sessionID()
			r.mu.Lock()
			state.Holder = r.holder
			state.Mine = a.mayWrite(r, client, own) || r.holder != "" && server.Attached(ctx, activeID)
			r.mu.Unlock()
		}
		return deliver(event)
	}
	if err := a.attachOpening(r, client); err != nil {
		return connect.NewError(connect.CodeResourceExhausted, err.Error())
	}
	defer a.detach(r, client)
	// The stream counts as opening until its watcher is registered, or until it gives up before that (streamOpened).
	unregistered := true
	defer func() {
		r.mu.Lock()
		if unregistered {
			r.streamOpened()
		}
		r.mu.Unlock()
	}()
	store, err := a.store()
	if err != nil {
		return err
	}
	// Closed when the run releases, sending events through the watcher backlog.
	events, behind := make(chan *agentv1.WatchResponse), newBacklog()
	var pending []*agentv1.WatchResponse
	// Abort attachment if the run is released before watcher registration.
	gone, resumed := false, false
	// Whether a reply runs as the snapshot is taken, and the fan-out of subagents it holds, read in the hold of r.mu that registers
	// the watcher.
	busy, fanned := false, []*agentv1.WatchResponse(nil)
	// A cursor on the current numbering registers the watcher in the same hold of r.mu that reads the retained events, so the
	// stream neither misses nor repeats one and the transcript is not read at all.
	if from.epoch != "" && from.sequence > 0 {
		r.mu.Lock()
		if gone = !a.holds(r); !gone {
			if page := a.sequencer.since(r, from); !page.truncated {
				pending = append([]*agentv1.WatchResponse{cursorEvent(page.latest, page.epoch, true)}, page.events...)
				r.watchers[events] = behind
				r.streamOpened()
				unregistered, resumed, busy = false, true, r.busy
			}
		}
		r.mu.Unlock()
		if gone {
			return errUnwatched
		}
	}
	if !resumed {
		state := a.state(r)
		err = a.replayed(ctx, r, store, r.sessionID, func(messages []*sessionsv1.Message) {
			if gone = !a.holds(r); gone {
				return
			}
			shown := messages[:0:0]
			for _, message := range messages {
				if message.GetId() > after {
					shown = append(shown, message)
				}
			}
			latest, epoch := a.sequencer.position(r)
			pending = append([]*agentv1.WatchResponse{cursorEvent(latest, epoch, from.joining)}, a.opening(r, state, shown, noted)...)
			busy, fanned = r.busy, r.fanout.events()
			r.watchers[events] = behind
			r.streamOpened()
			unregistered = false
		})
		if err != nil {
			return err
		}
		if gone {
			return errUnwatched
		}
	}
	defer func() {
		r.mu.Lock()
		delete(r.watchers, events)
		r.mu.Unlock()
	}()
	// The snapshot carries the reply's whole fan-out of subagents, then the active subagents it does not hold, read after
	// registration so none starting concurrently are missed. A resumed stream already holds their events in sequence.
	if !resumed {
		pending = append(append(pending, fanned...), a.atWork(r, fanned)...)
	}
	// The end of the snapshot tells the client that whatever it did not send is empty.
	pending = append(pending, snapshotEnd(busy, true))
	for _, event := range pending {
		if err := send(event); err != nil {
			return err
		}
	}
	flush := func() error {
		r.mu.Lock()
		taken := behind.take()
		r.mu.Unlock()
		for _, event := range taken {
			if err := send(event); err != nil {
				return err
			}
		}
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-a.ctx.Done():
			return connect.NewError(connect.CodeUnavailable, "icebath is shutting down.")
		case <-behind.wake:
			if err := flush(); err != nil {
				return err
			}
		case <-events:
			// Flush buffered events before closing so the client reconnects to the next owner.
			if err := flush(); err != nil {
				return err
			}
			return connect.NewError(connect.CodeAborted, "This process released the session, so the window opens it again.")
		}
	}
}

// backlog buffers watch responses for a client, coalescing consecutive non-restart deltas (guarded by r.mu).
type backlog struct {
	events []*agentv1.WatchResponse
	wake   chan struct{}
}

func newBacklog() *backlog {
	return &backlog{wake: make(chan struct{}, 1)}
}

// add appends event to the backlog and wakes the watcher, guarded by r.mu.
func (b *backlog) add(event *agentv1.WatchResponse) {
	n := len(b.events)
	last, next := (*agentv1.Delta)(nil), event.GetDelta()
	if n > 0 {
		last = b.events[n-1].GetDelta()
	}
	if last != nil && next != nil && !last.GetRestart() && !next.GetRestart() {
		merged := deltaEvent(last.GetText()+next.GetText(), last.GetReasoning()+next.GetReasoning())
		// A merged delta stands for every delta up to the newest one it holds.
		merged.Sequence = event.GetSequence()
		b.events[n-1] = merged
	} else {
		b.events = append(b.events, event)
	}
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

// take drains and clears all buffered events, guarded by r.mu.
func (b *backlog) take() []*agentv1.WatchResponse {
	taken := b.events
	b.events = nil
	return taken
}

// atWork returns subagent start events for the active subagents under r that the fan-out events fanned do not already carry.
func (a *Agent) atWork(r *run, fanned []*agentv1.WatchResponse) []*agentv1.WatchResponse {
	known := map[string]bool{}
	for _, event := range fanned {
		known[event.GetSubagent().GetId()] = true
	}
	var out []*agentv1.WatchResponse
	for _, c := range a.tree.snapshot() {
		if c.root() != r || known[c.id] {
			continue
		}
		event := c.event("start")
		if event.GetStatus() == "queued" {
			event.Kind = "spawn_requested"
		}
		out = append(out, &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Subagent{Subagent: event}})
	}
	return out
}

// replayed reads the display transcript under writing.Lock and invokes take under r.mu so live events follow seamlessly.
func (a *Agent) replayed(ctx context.Context, r *run, store sessions.Store, id func() string, take func(messages []*sessionsv1.Message)) error {
	r.writing.Lock()
	defer r.writing.Unlock()
	// Include prior compaction lineage segments within the reopen limit (lineageWhole).
	lineage, err := store.ResumeLineage(ctx, id())
	if err != nil {
		return err
	}
	whole, err := a.lineageWhole(ctx, store, id(), lineage)
	if err != nil {
		return err
	}
	messages, err := store.Conversation(ctx, id(), sessions.Display, whole)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	take(messages)
	return nil
}

// opening builds the initial WatchResponse sequence (state, title, messages, notices, and live status), skipping noted prior notices.
func (a *Agent) opening(r *run, state *agentv1.WatchResponse, messages []*sessionsv1.Message, noted int) []*agentv1.WatchResponse {
	// Always emit Title so clients clear stale titles when empty.
	pending := []*agentv1.WatchResponse{state, {Event: &agentv1.WatchResponse_Title{Title: r.title}}}
	noted = min(max(noted, 0), len(r.notices))
	cfg := a.config.In(r.profile)
	for _, message := range messages {
		for ; noted < len(r.notices) && r.notices[noted].after < message.GetId(); noted++ {
			pending = append(pending, noticeEvent(r.notices[noted].text))
		}
		pending = append(pending, messageEvent(a.showMessage(cfg, message)))
	}
	for ; noted < len(r.notices); noted++ {
		pending = append(pending, noticeEvent(r.notices[noted].text))
	}
	if r.busy {
		pending = append(pending, busyEvent(true))
	}
	if len(r.waitingMessages()) > 0 {
		pending = append(pending, queueEvent(r))
	}
	// Suppress deltas during muted diagnostic turns (muted.go).
	if r.text.Len()+r.reasoning.Len() > 0 && !r.muted {
		pending = append(pending, deltaEvent(r.text.String(), r.reasoning.String()))
	}
	if prompts := a.approvals.Pending(r.sessionID()); len(prompts) > 0 {
		pending = append(pending, approvalsEvent(prompts))
	}
	if r.questions != nil {
		pending = append(pending, questionsEvent(r.questions))
	}
	if staged := a.staging.list(r.sessionID()); len(staged) > 0 {
		pending = append(pending, attachedEvent(staged))
	}
	// Replay exhausted-account prompts to newly attached watchers.
	if r.heldOn != "" && r.limit != nil {
		pending = append(pending, &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Exhausted{Exhausted: r.limit}})
	}
	if doing := r.activityNow(); doing != "" {
		pending = append(pending, activityEvent(doing))
	}
	// Add the task list, and hide what a Bot Session's watchers are never shown (shown.go).
	pending = r.opens(pending, messages)
	return pending
}

func (a *Agent) store() (sessions.Store, error) {
	return a.sessions.Of(a.config)
}

// run returns the active run for id, claiming it in this process if unowned.
func (a *Agent) run(id string) (*run, error) {
	if r := a.here(id); r != nil {
		return r, nil
	}
	store, err := a.store()
	if err != nil {
		return nil, err
	}
	session, err := store.Get(a.ctx, id)
	if err != nil {
		return nil, err
	}
	next, crossed, err := sessionTipInProfile(a.ctx, store, session)
	if err != nil {
		return nil, a.tipUnread(a.ctx, id, err)
	}
	// A run is what a session is written through, and a session that continued in another profile is written there.
	if crossed {
		return nil, continuedElsewhere()
	}
	if r := a.here(next.GetId()); r != nil {
		return r, nil
	}
	return a.runOf(store, next)
}

// profileName returns the session's profile name.
func (r *run) profileName() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.profile
}

// settings returns profile, session override, and active per-turn settings merged.
func (a *Agent) settings(r *run) *config.Config {
	r.mu.Lock()
	w := r.wants
	r.mu.Unlock()
	return a.settingsWith(r, w)
}

// settingsWith merges profile settings, session overrides, and optional per-turn wants.
func (a *Agent) settingsWith(r *run, w *wants) *config.Config {
	r.mu.Lock()
	defer r.mu.Unlock()
	overrides := r.overrides
	if w != nil {
		overrides = overrides.Merge(w.settings, nil)
	}
	return a.config.In(r.profile).With(overrides.Layer())
}

// ownSettings returns session settings excluding per-turn wants.
func (a *Agent) ownSettings(r *run) *config.Config {
	return a.settingsWith(r, nil)
}

// start launches the worker loop for r if still active and transfers queued messages if released. Requires r.mu.
func (a *Agent) start(r *run) error {
	a.mu.Lock()
	if a.ctx.Err() != nil {
		a.mu.Unlock()
		return connect.NewError(connect.CodeUnavailable, "icebath is shutting down.")
	}
	if !a.runsHere(r) {
		a.mu.Unlock()
		a.carryQueue(r)
		return nil
	}
	r.markBusy(true)
	r.began = time.Now()
	// Linked chats read the quiet mark of the first job with the busy event (chats.go).
	if at := slices.IndexFunc(r.queue, r.startable); at >= 0 {
		r.quiet = r.queue[at].quiet
	}
	r.publish(busyEvent(true))
	a.working.Add(1)
	a.mu.Unlock()
	go a.work(r)
	return nil
}

// aside runs background work tracked by working, returning false if shutting down.
func (a *Agent) aside(work func()) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ctx.Err() != nil {
		return false
	}
	a.working.Add(1)
	go func() {
		defer a.working.Done()
		defer spared("background work of a session")
		work()
	}()
	return true
}

// outside runs store writes outside memlock, running asynchronously during shutdown until drained.
func (a *Agent) outside(work func()) bool {
	if a.aside(work) {
		return true
	}
	if len(memlock.Held()) == 0 {
		work()
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.drained {
		return false
	}
	a.closing.Add(1)
	go func() {
		defer a.closing.Done()
		defer spared("saving a session while icebath stops")
		work()
	}()
	return true
}

// held returns all active runs in this process.
func (a *Agent) held() []*run {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Collect(maps.Values(a.runs))
}

// holds reports whether r is still active in this process and not shutting down.
func (a *Agent) holds(r *run) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ctx.Err() == nil && a.runsHere(r)
}

// runsHere reports whether r is present in a.runs under any key. Requires a.mu.
func (a *Agent) runsHere(r *run) bool {
	for _, held := range a.runs {
		if held == r {
			return true
		}
	}
	return false
}

// startable reports whether q is unblocked and not waiting behind an interrupted turn. Requires r.mu.
func (r *run) startable(q queued) bool {
	return r.goes(q) && (!r.awaiting || q.admission == "")
}

// runnable reports whether r has a resumed turn or startable queued message. Requires r.mu.
func (r *run) runnable() bool {
	return r.pauseQueue == 0 && !r.heldOver() && (r.again || slices.ContainsFunc(r.queue, r.startable))
}

func (a *Agent) work(r *run) {
	defer a.working.Done()
	// A panic in the loop's own bookkeeping is logged, lets go of what the pass held and leaves the run idle instead of ending the
	// process (crash.go).
	var held heldTurn
	defer a.rescued(r, r.profileName(), &held)
	var wait lingering
	// Unread steering is cleared after a turn runs, while steering sent before the first turn stays for its first step.
	ran := false
	for {
		held = heldTurn{}
		r.mu.Lock()
		// Clear any unadopted pre-landed background result from the previous turn.
		r.landed = nil
		if r.child == nil && ran {
			a.unsteered(r)
		}
		if !r.runnable() && a.ctx.Err() == nil && wait.due(r) {
			r.mu.Unlock()
			if a.linger(r, &wait) {
				continue
			}
			r.mu.Lock()
		}
		// Preserve queued user messages if the session was released mid-turn.
		dropped := !a.holds(r)
		if !r.runnable() || dropped {
			if dropped && a.ctx.Err() == nil {
				a.leave(r)
			}
			// An unexecuted reclaimed turn is marked unknown again so /continue can pick it up.
			resumed := ""
			if dropped && r.again {
				resumed = r.life.resumed
				r.again, r.life.resumed, r.life.resuming = false, "", ""
			}
			r.markBusy(false)
			r.wait = ""
			r.started, r.asker, r.viewer, r.quiet = "", approvals.Asker{}, false, false
			// Nothing an unattended turn approved carries past it (finite.go).
			r.unattended.Store(false)
			r.publish(busyEvent(false))
			// The reply's subagents are saved now, or once the last of them completes (spawntrees.go).
			a.replied(r)
			// A session left idle by a job other than its own idle summary is summarized once its idle policy passes (idle.go).
			rearm := !dropped && ran && !r.idler.ran
			r.mu.Unlock()
			a.unstarted(r, resumed)
			if rearm {
				a.aside(func() { a.idleArm(r) })
			}
			// Extension cards that waited for the reply land now that the session is idle (extended.go).
			if !dropped {
				a.aside(func() { a.postCards(r) })
				// A session its last client left ends now that its work finished (closes.go).
				a.settleRun(r)
			}
			return
		}
		text, admission := queued{}, ""
		if r.again {
			r.again, admission, r.life.resumed = false, r.life.resumed, ""
			// Restore per-run wants and author attribution for reclaimed turns.
			if c := r.reclaimed; c != nil && c.key == admission {
				if c.wants != nil {
					text.wants, text.auto = c.wants, true
				}
				text.author, text.flags, text.voice = c.author, c.flags, c.voiced
				// The resumed reply still answers the chat message it began for, and asks that message's sender.
				text.answers, text.asker = c.answers, c.asker
			}
		} else {
			// The first startable message is selected, skipping held or blocked items.
			at := slices.IndexFunc(r.queue, r.startable)
			text = r.queue[at]
			r.queue = slices.Delete(r.queue, at, at+1)
			admission = text.admission
			r.publishQueue()
			// A notice whose results the agent already read, such as a process completion it waited on, polled or read the log of,
			// starts no turn and counts as no resume, as its title was shown when it was delivered.
			if unclaimed(text) && a.tools.Settled(text.key) {
				r.mu.Unlock()
				continue
			}
			// A background result for a session nobody watches is written into it as a note its next turn reads, with no model call,
			// unless the session carries on from it (notes.go).
			if text.notice {
				r.mu.Unlock()
				if a.noteUnviewed(r, text) {
					continue
				}
				r.mu.Lock()
			} else {
				r.unwatchedWakes = 0
			}
		}
		held.took, held.admission = true, admission
		// Any job ends the idle stretch, and only the idle summary itself keeps the stretch marked as handled (idle.go).
		r.idler.stop()
		r.idler.ran = text.compact != nil && text.compact.idle
		r.quiet = text.quiet
		principal := a.principalOf(r)
		// Configure execution kind and hosted guard for the upcoming turn.
		r.entering = turnEntry{kind: r.worker, hosted: text.hosted}
		if text.ticket != nil && text.ticket.worker != "" {
			r.entering.kind = text.ticket.worker
		}
		ctx, stop := context.WithCancel(a.ctx)
		held.stop = stop
		if text.scope != nil {
			ctx = text.scope(ctx)
		}
		// Reset per-turn metrics and state.
		r.stop, r.usedUp, r.turnCalls, r.turnOutput = stop, false, r.spent.calls, r.spent.Output
		r.halt, r.severed, r.tallied = "", hooks.Turn{}, turnTally{}
		r.turnID, r.turnRow, r.turnExit = "", 0, ""
		r.turnAnswers, r.turnUnasked = "", false
		r.started, r.asker, r.viewer = text.started, text.asker, text.viewer
		// A client's single-query flags bind the turn it sent and no other (finite.go).
		r.bindFlags(text.flags)
		// Snapshot last sent request to distinguish requests made by this turn.
		before := r.sent
		if text.ticket != nil {
			text.ticket.began(stop)
			held.ticket = text.ticket
		}
		r.mu.Unlock()
		// Plugins see a client's open of the session before the model does (sessionopen.go).
		a.openSettled(ctx, r)
		// Drop queued goal continuations if the goal is no longer active.
		if text.goal && !a.goalGoes(ctx, r) {
			a.settleAdmission(r, admission)
			stop()
			continue
		}
		// Background results are persisted once before the turn and skipped if already answered.
		if text.owed != "" && !a.land(ctx, r, text) {
			stop()
			continue
		}
		// Admit per-run settings messages at turn start so interrupted turns preserve their settings.
		if admission == "" && text.wants != nil && text.compact == nil && !text.notice && text.owed == "" {
			key, err := a.admitNow(r, cmp.Or(text.principal, principal), text.request, text.text, text.wants, text.hosted, text.byline)
			if err != nil && !refusedFor(err) {
				log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not record runner message for session")
			}
			admission, held.admission = key, key
		}
		// Apply per-turn settings only for the duration of this turn.
		if text.wants != nil {
			a.want(r, text.wants)
		}
		began := time.Now()
		finish, err := a.enter(ctx, r, admission)
		held.finish, held.admission = finish, ""
		if err != nil && waitsBehindCut(err) && text.ticket == nil {
			// Re-queue behind the interrupted turn and await resolution.
			a.unwant(r)
			stop()
			r.mu.Lock()
			r.place(text.admitted(admission))
			r.publishQueue()
			a.refusedNoted(r, err.Error())
			r.mu.Unlock()
			a.awaitResolved(r)
			continue
		}
		if err != nil && blocking(err) {
			// Settle non-cut-off blocking refusals and remove from queue.
			a.settleAdmission(r, admission)
		}
		// Capture turn identifiers before settlement clears them.
		turn, row, exit := "", int64(0), ""
		// Compute failure card, user error, and sign-in state once for settlement and watchers.
		var report endReport
		var told error
		var signIn *agentv1.SignIn
		known := false
		// Read stopped once so settlement and callers agree.
		stopped := false
		// A turn with a ledger claim is kept for /continue when icebath stops it by stopping itself (stopped.go).
		claimed := false
		if err == nil {
			// A panic in the reply or summary fails this job alone and is recorded and told like any failure (crash.go).
			if text.compact != nil {
				err = a.guarded(r, "summarizing the session", func() error { return a.compactNow(ctx, r, text.compact) })
			} else {
				err = a.guarded(r, "writing the reply", func() error { return a.turn(ctx, r, text) })
			}
			stopped = ctx.Err() != nil
			r.mu.Lock()
			turn, row, exit = r.turnID, r.turnRow, r.turnExit
			// Success clears the muted state, while failed muted turns stay muted for error delivery.
			r.muted = r.muted && err != nil
			// Hold new turns if context overflow requires session rollover.
			a.outgrew(r, text, exit, err)
			r.mu.Unlock()
			report, known = a.reported(r, err, stopped, exit, before), true
			r.mu.Lock()
			told, signIn = a.toldOf(r, err, stopped, exit, report)
			claimed = r.claimed != nil
			if c := r.claimed; c != nil {
				c.kept.reason, c.kept.retryable = report.reason, report.retryable
				if told != nil {
					c.kept.failure = told.Error()
				}
			}
			r.mu.Unlock()
			held.finish = nil
			finish(outcomeAs(stopped, err))
			// Evaluate standing goals on successful non-automated turns using the turn context.
			if err == nil && ctx.Err() == nil && text.compact == nil && !text.auto {
				r.mu.Lock()
				reply := r.final
				r.mu.Unlock()
				a.afterTurn(ctx, r, reply, began)
			}
			// The goal judge writes after the reply and a heartbeat counts its next wakeup from the session's last use, so the
			// controls are published once the turn's own work is done. controlled sends nothing when they did not change.
			if r.subagent() == nil {
				a.aside(func() { a.controlled(r) })
			}
		} else if text.owed != "" {
			// Return unadopted background results to the queue if turn entry fails.
			a.holdBack(r, text)
		}
		a.unwant(r)
		if known {
			// Treat post-turn cancellations (e.g. during goal evaluation) as stops.
			stopped = stopped || err == nil && report.card == nil && ctx.Err() != nil
		} else {
			// Compute failure report outside r.mu since it reads provider and credential registries.
			stopped = ctx.Err() != nil
			report = a.reported(r, err, stopped, exit, before)
		}
		// The turn boundary sums the turn up in one line, read from the stored transcript outside r.mu.
		summed := ""
		if turn != "" {
			summed = a.turnWords(a.ctx, r.sessionID())
		}
		// Only completed one-shot queries linger for background work.
		wait.done = wait.done || wait.rounds == 0 && err != nil
		r.mu.Lock()
		// Clear resuming key once the reclaimed turn has run, settled, or been refused.
		if admission != "" && r.life.resuming == admission {
			r.life.resuming = ""
		}
		r.text.Reset()
		r.reasoning.Reset()
		failed := false
		// Capture stop cause and turn state for agent_loop_stopped hooks.
		cause, severed := r.halt, r.severed
		if !known {
			told, signIn = a.toldOf(r, err, stopped, exit, report)
		}
		// Set before the failure notice is published, which a chat follower reads them with (chatinputs.go).
		r.failedWhy, r.failedUntil = failedWith(err, stopped)
		switch {
		case stopped:
			a.stoppedTold(r, cause, claimed)
		case err != nil:
			a.failedNoted(r, told.Error())
			failed = true
			if signIn != nil {
				r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_SignIn{SignIn: signIn}})
			}
			if report.card != nil {
				r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Failure{Failure: report.card}})
			}
		case report.card != nil:
			// Surface turn-level failure exits without an error via their failure card.
			failed = true
			r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Failure{Failure: report.card}})
		}
		if !failed && !stopped {
			r.limit, r.exhausted = nil, ""
		}
		if was := r.failed; was != failed {
			r.failed = failed
			if r.stir != nil {
				r.stir()
			}
		}
		// Emit turn boundary metadata (UserRow is 0 when no user message was stored).
		if turn != "" {
			r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Turn{Turn: &agentv1.TurnBoundary{TurnId: turn, UserRow: row, Exit: exit,
				Summary: summed}}})
		}
		// Re-enable normal output after turn completion.
		r.muted = false
		if text.ticket != nil {
			end := turnEnd{reply: r.final, err: cmp.Or(told, err), stopped: stopped, halted: cause, exhausted: r.usedUp,
				answered: r.spent.calls - r.turnCalls, turn: turn, row: row, exit: exit, models: r.explainers(), tally: r.tallied}
			if r.usedUp {
				end.budget = r.steps
			}
			if !stopped {
				end.reason, end.retryable = report.reason, report.retryable
			}
			if failure, ok := errors.AsType[*provider.APIError](err); ok {
				end.cause, end.provider = string(failure.Kind), failure.Provider
				end.resets = limitResetAt(err)
			}
			text.ticket.end(end)
			held.ticket = nil
		}
		// Requeue unread steering before checking account exhaustion so holds cover it.
		ran = true
		if r.child == nil {
			a.unsteered(r)
		}
		r.mu.Unlock()
		// A wait armed for an account's reset belongs to the reply that failed before it. A reply that went through since has taken that
		// failure's place, so the wait goes before its timer takes this reply back and sends its message again. The waits file is written
		// outside r.mu, and only when a wait is armed.
		if !failed && !stopped && a.waits.armed(r.sessionID()) {
			a.cancelWait(r.profileName(), r.sessionID())
		}
		// Report account exhaustion and hold queued messages unless the turn used a per-run routed model.
		if failed && (text.wants == nil || !text.wants.routed) && accountLimitFailure(err) {
			a.exhaustedAccount(r, err, before)
		}
		if stopped {
			a.loopStopped(r, severed, cause)
		}
		stop()
	}
}

// endReport stores the failure card, reason code, and retryability for a turn outcome.
type endReport struct {
	card      *agentv1.Failure
	reason    string
	retryable bool
}

// reported builds the endReport for a failed or exited turn outside r.mu.
func (a *Agent) reported(r *run, err error, stopped bool, exit string, before *sentRequest) endReport {
	var out endReport
	verdict, named := agentfailure.ExitOf(exit)
	if stopped || err == nil && !named {
		return out
	}
	settings := a.settings(r)
	r.mu.Lock()
	sent := r.sent
	var signIn *signInFailure
	var active provider.Route
	if f := r.failover; f != nil && f.active.Model != "" {
		signIn, active = f.signIn, f.active
	}
	r.mu.Unlock()
	route := a.failedRoute(r, settings, err, sent, before)
	instance, _ := a.providers.Instance(settings, route.Provider)
	// The failure's words name a reset time on the clock of the profile's time zone.
	zone, _ := settings.Zone()
	now := time.Now()
	switch {
	case err != nil:
		var credential credentials.Credential
		if instance.ID != "" {
			credential, _ = a.credentials.Credential(a.credentials.Carried(instance, route))
		}
		surface, ok := agentfailure.Of(err, route, instance, credential)
		if ok && signIn != nil && routeKey(route) == routeKey(active) && route.Account == active.Account {
			if main, found := a.providers.Instance(settings, signIn.provider); found {
				surface = surface.Primary(main)
			}
		}
		if ok {
			if ex, hasEx := errors.AsType[*exhausted](err); hasEx {
				surface.Resets = ex.resets
			}
			out.card = surface.Proto(now, zone)
		}
		failure, refused := errors.AsType[*provider.APIError](err)
		stands, standing := agentfailure.Verdict(exit)
		switch {
		case standing:
			out.reason, out.retryable = stands.Code, stands.Retryable
		case refused:
			out.reason, out.retryable = string(agentfailure.ReasonOf(failure)), failure.Retryable()
		case ok:
			out.reason, out.retryable = surface.Code, surface.Retryable
		}
	case named:
		out.reason, out.retryable = verdict.Code, verdict.Retryable
		if verdict.Fails {
			out.card = verdict.Surface(route, instance).Proto(now, zone)
		}
	}
	return out
}

// toldOf formats the masked failure error and optional sign-in prompt for a turn. Requires r.mu.
func (a *Agent) toldOf(r *run, err error, stopped bool, exit string, report endReport) (error, *agentv1.SignIn) {
	switch {
	case stopped:
	case err != nil:
		words, signIn := a.ledFailure(r, err)
		return errors.New(words), signIn
	case report.card != nil:
		return errors.New(agentfailure.Told(exit, report.card.GetCode(), report.card.GetProviderTitle(), cmp.Or(r.asked, r.model))), nil
	}
	return nil, nil
}

// explainers returns model names relevant to explaining a turn outcome. Requires r.mu.
func (r *run) explainers() []string {
	models := []string{r.asked, r.model}
	if r.sent != nil {
		models = append(models, r.sent.route.Model)
	}
	return models
}

// failedRoute returns the route used by this turn or falls back to the current or main route.
func (a *Agent) failedRoute(r *run, settings *config.Config, err error, sent, before *sentRequest) provider.Route {
	if sent != nil && sent != before {
		return sent.route
	}
	if _, route, routeErr := a.currentBy(r, a.viewing(r)); routeErr == nil {
		return route
	}
	return a.unrouted(r, settings, err)
}

// state builds the current WatchResponse state snapshot, falling back to cached session metadata if the store is unreadable.
func (a *Agent) state(r *run) *agentv1.WatchResponse {
	var read *sessionsv1.Session
	store, err := a.store()
	if err == nil {
		read, err = store.Get(a.ctx, r.sessionID())
	}
	if err != nil {
		store = nil
	}
	r.mu.Lock()
	session := r.known
	if read != nil {
		// Preserve cached preview when store.Get omits it.
		if session.GetId() == read.GetId() && read.GetPreview() == "" {
			read.Preview = session.GetPreview()
		}
		session, r.known = read, read
	}
	r.mu.Unlock()
	started := a.startOf(r, store, session)
	cost := costOf(session)
	settings := a.settings(r)
	busy := settings.GetString(agentconfig.BusyInputMode)
	var route provider.Route
	var effort, model, account, speed, routeFrom string
	var fastUntil *timestamppb.Timestamp
	if recordedElsewhere(session) {
		// Use route metadata recorded by the remote owning process.
		route = provider.Route{Provider: session.GetProvider(), Model: session.GetModel(), Account: session.GetAccount()}
		model, effort, speed, routeFrom = route.Model, session.GetEffort(), session.GetSpeed(), session.GetRouteFrom()
		if instance, ok := a.providers.Instance(settings, route.Provider); ok && route.Account != "" {
			account = accountTitle(instance, route.Account)
		}
	} else {
		// Read account state from storage without triggering token renewal.
		route, effort = a.ownBy(r, a.viewing(r))
		// Format model as written in settings and resolve account title.
		model = route.Model
		if instance, ok := a.providers.Instance(settings, route.Provider); ok {
			model = a.shownRoute(r, instance, route)
			if held := cmp.Or(route.Account, r.seat.AccountOn(instance.ID)); held != "" {
				account = accountTitle(instance, held)
			}
			if !r.reading && route.Model != "" && a.contexts != nil && a.contexts.Engine(r.sessionID()) == nil {
				a.openEngine(r, settings, instance, route)
			}
		}
		speed, fastUntil = a.speedState(r)
		routeFrom = r.ownStands()
	}
	used, window, estimated, compressions, source := a.dialOf(r, read)
	// The maximum of local engine and stored counters is used across session segments.
	if store != nil {
		if kept, err := store.Counters(a.ctx, r.sessionID()); err == nil {
			compressions = max(compressions, kept.Compressions)
		}
	}
	// Determine whether the context window is pinned or inferred from local config.
	marker := a.windowMarker(a.ctx, settings, route, window)
	title := a.providerTitle(settings, route.Provider)
	goal := shownGoal(session)
	mixture := a.mixtureOf(r)
	folder, project := a.locatedIn(session)
	_, from := a.effortOf(r, false)
	images := a.takesImages(r, settings, route)
	modelFrom, nextModel := a.modelReach(r)
	hit := cacheHit(session)
	// Read prompt cache state before acquiring r.mu.
	cache := a.promptCacheState(r)
	r.mu.Lock()
	defer r.mu.Unlock()
	latency, rate := r.spent.pace()
	// Populate listing fallback route before the first model call.
	r.routed = routedAs{provider: title, model: route.Model}
	requested, served := r.modelsAsked()
	// Per-client fields (ProfileInUse, Mine) are populated per watcher on send.
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_State{State: &agentv1.State{
		Started:          started,
		CacheHit:         hit,
		Latency:          latency,
		TokensPerSecond:  rate,
		Background:       int32(r.background),
		Speed:            speed,
		FastUntil:        fastUntil,
		ModelFrom:        modelFrom,
		ModelOnce:        nextModel,
		Goal:             goal,
		Mixture:          mixture,
		Profile:          r.profile,
		Provider:         route.Provider,
		ProviderTitle:    title,
		Model:            model,
		ReasoningEffort:  effort,
		Yolo:             a.approvals.Skipping(settings, r.sessionID()),
		ApprovalMode:     a.approvals.Own(settings, r.sessionID()),
		ContextUsed:      int64(used),
		ContextMax:       int64(window),
		ContextMarker:    marker,
		ContextEstimated: estimated,
		ContextSource:    source,
		Compressions:     int32(compressions),
		Cost:             cost,
		BusyInputMode:    busy,
		Directory:        folder,
		Project:          project,
		EffortFrom:       from,
		Images:           images,
		Account:          account,
		Owner:            session.GetOwner(),
		Holder:           r.holder,
		Columns:          int32(r.columns),
		Rows:             int32(r.rows),
		Relation:         session.GetRelation(),
		ParentId:         session.GetParentId(),
		ConversationId:   session.GetConversationId(),
		RouteFrom:        routeFrom,
		ReplyOutput:      max(r.spent.Output-r.turnOutput, 0),
		PromptCache:      cache,
		RequestedModel:   unlessShown(requested, route.Model, model),
		ServedModel:      unlessShown(served, route.Model, model),
	}}}
}

// modelsAsked returns the requested and served models for the last call, mapping fallback models back to primary when unattributed. Requires r.mu.
func (r *run) modelsAsked() (string, string) {
	requested, served := r.asked, r.served
	if f := r.failover; f != nil && f.active.Model != "" && f.primary.Model != "" && f.primary.Model != f.active.Model &&
		requested == f.active.Model && (served == "" || served == requested) {
		return f.primary.Model, f.active.Model
	}
	return requested, served
}

// unlessShown returns model unless it already matches one of shown.
func unlessShown(model string, shown ...string) string {
	if slices.Contains(shown, model) {
		return ""
	}
	return model
}

// recordedElsewhere reports whether a remote owning process recorded a route on session.
func recordedElsewhere(session *sessionsv1.Session) bool {
	owner := session.GetOwner()
	return owner != nil && !owner.GetHere() && (session.GetProvider() != "" || session.GetModel() != "")
}

// ownStands returns why the session's own route is active, or the prior fallback reason while a temporary route is active.
func (r *run) ownStands() string {
	// The saved failover state is read under the lock, since a provider change writes it there while the turn runs (followStanding).
	r.mu.Lock()
	v, mix, w := r.voice, r.mix, r.wants
	var set *failover
	bound := true
	switch {
	case w != nil && w.routed:
		set = w.prior
	case mix != nil:
		set = mix.prior
	case v != nil && v.bound:
		set = v.prior
	default:
		bound = false
	}
	fellBack := set != nil && set.active.Model != ""
	r.mu.Unlock()
	switch {
	case !bound:
		return r.stands()
	case fellBack:
		return StandsFallback
	}
	return ""
}

// openEngine initializes the context engine for a newly claimed session while holding the ownership lock.
func (a *Agent) openEngine(r *run, settings *config.Config, instance provider.Instance, route provider.Route) {
	id := r.sessionID()
	unlock := a.life.owning.lock(id)
	defer unlock()
	if a.here(id) == r {
		// Initialize offline from local config to avoid network calls during state inspection.
		a.engine(r, a.contextEnv(models.Offline(a.ctx), r, settings, instance, route, a.helpers(r, settings, route)))
	}
}

// routedAs caches the display provider title and model from the last state snapshot.
type routedAs struct {
	provider, model string
}

// costOf returns the actual recorded cost if positive, otherwise the estimated cost.
func costOf(session *sessionsv1.Session) float64 {
	if actual := session.GetUsage().GetActualCost(); actual > 0 {
		return actual
	}
	return session.GetUsage().GetEstimatedCost()
}

// dial returns context usage, window size, estimation flag, and compression count.
func (a *Agent) dial(r *run) (int, int, bool, int) {
	used, window, estimated, compressions, _ := a.dialOf(r, nil)
	return used, window, estimated, compressions
}

// dialOf returns context metrics and source label, reusing cached measurements when the transcript mark is unchanged.
func (a *Agent) dialOf(r *run, session *sessionsv1.Session) (int, int, bool, int, string) {
	if a.contexts == nil {
		return 0, 0, false, 0, sourceLocal
	}
	engine := a.contexts.Engine(r.sessionID())
	if engine == nil {
		return 0, 0, false, 0, sourceLocal
	}
	status := engine.Status()
	store, err := a.store()
	if err != nil || status.Window <= 0 {
		return 0, 0, false, status.Compressions, sourceLocal
	}
	id := r.sessionID()
	// Skip anchor restoration if the session record has no stored token count.
	restoring := session == nil || keepsAnchor(session)
	at := markOf(a.ctx, store, id)
	if used, estimated, ok := r.unmoved(at, restoring); ok {
		r.mu.Lock()
		source := r.sizedSource
		r.mu.Unlock()
		return min(used, status.Window), status.Window, estimated, status.Compressions, cmp.Or(source, sourceLocal)
	}
	history, err := store.Messages(a.ctx, id, sessions.Model)
	if err != nil || len(history) == 0 {
		return 0, status.Window, false, status.Compressions, sourceLocal
	}
	if restoring {
		a.restoreAnchor(a.ctx, r, history)
	}
	used, estimated := r.measured(history, at)
	source := contextSource(r.pricing().anchor, history)
	r.mu.Lock()
	r.sizedSource = source
	r.mu.Unlock()
	return min(used, status.Window), status.Window, estimated, status.Compressions, source
}

func (a *Agent) changed(r *run) {
	state := a.state(r)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.publish(state)
}

// effort returns the active reasoning effort, prioritizing voice and mixture overrides over session settings.
func (a *Agent) effort(r *run) string {
	// Priority: subagent effort > per-turn wants > session setting > model effort > profile effort.
	effort, _ := a.effortOf(r, true)
	r.mu.Lock()
	v, mix := r.voice, r.mix
	r.mu.Unlock()
	if v != nil && v.effort != "" {
		effort = v.effort
	}
	if mix != nil && mix.m.effort != "" {
		effort = mix.m.effort
	}
	return effort
}

// ownEffort returns the session's configured effort excluding per-turn wants.
func (a *Agent) ownEffort(r *run) string {
	effort, _ := a.effortOf(r, false)
	return effort
}

// append persists a message and publishes it to watchers under r.writing.
func (a *Agent) append(store sessions.Store, r *run, message *sessionsv1.Message) error {
	r.writing.Lock()
	defer r.writing.Unlock()
	return a.appendWriting(store, r, message)
}

// appendWriting is append for a caller that already holds r.writing, such as one that checks the run is idle and writes in one step.
func (a *Agent) appendWriting(store sessions.Store, r *run, message *sessionsv1.Message) error {
	r.mu.Lock()
	r.charged(message)
	landed, muted := r.landed, r.muted
	r.mu.Unlock()
	// Hide messages produced during muted diagnostic turns from transcript display.
	if muted {
		hideMuted(message)
	}
	if landed != nil && message.GetRole() == sessionsv1.Role_ROLE_USER {
		if adopted, err := a.adopt(store, r, landed, message); adopted || err != nil {
			return err
		}
	}
	// A message a store outage holds comes back without error and is shown without a row ID, as a diverted one is (outage.go).
	if err := a.persist(store, r, message); err != nil {
		if err := a.divert(r, err, message); err != nil {
			return err
		}
	}
	a.shedCheckpoints(store, r, message)
	cfg := a.settings(r)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.text.Reset()
	r.reasoning.Reset()
	r.shown = max(r.shown, message.GetId())
	r.publish(messageEvent(a.showMessage(cfg, message)))
	return nil
}

// land persists a background delegation result once via AppendOnce before turn start, adopting it on the next turn or holding it if rejected.
func (a *Agent) land(ctx context.Context, r *run, q queued) bool {
	store, err := a.store()
	if err != nil {
		a.holdBack(r, q)
		return false
	}
	key, err := sessions.DeliveryKey(q.owed, q.deliveryNote())
	if err != nil {
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Deferred background result missing delegation ID")
		a.holdBack(r, q)
		return false
	}
	id := r.sessionID()
	message := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: cmp.Or(q.display, q.text), DataUse: q.dataUse}
	// The result is drawn as its card with its headline, never as a person's message, as the turn's own row would be (turn.go row).
	if q.notice {
		message.Display, message.Shown = noticeDisplay(q.kind, q.title), q.title
	}
	r.writing.Lock()
	row, stored, err := store.AppendOnce(ctx, id, key, message)
	if err == nil && stored {
		cfg := a.settings(r)
		r.mu.Lock()
		r.landed = message
		r.shown = max(r.shown, message.GetId())
		r.publish(messageEvent(a.showMessage(cfg, message)))
		r.mu.Unlock()
	}
	r.writing.Unlock()
	switch {
	case err != nil:
		log.Info().Str("session", id).Str("delegation", q.owed).Err(err).Msg("Could not persist background result, leaving in queue")
		a.holdBack(r, q)
		return false
	case stored:
		return true
	}
	// If already persisted, open a turn only if nothing followed it, and otherwise mark delivered.
	found, err := a.unanswered(ctx, store, id, row)
	if err != nil {
		log.Info().Str("session", id).Str("delegation", q.owed).Err(err).Msg("Could not look up background result, leaving in queue")
		a.holdBack(r, q)
		return false
	}
	if found == nil {
		for _, id := range q.delegations() {
			a.async.told(id)
		}
		return false
	}
	r.mu.Lock()
	r.landed = found
	r.shown = max(r.shown, found.GetId())
	r.mu.Unlock()
	return true
}

// unanswered returns the message at row if it is the latest active message in the session, or nil otherwise.
func (a *Agent) unanswered(ctx context.Context, store sessions.Store, id string, row int64) (*sessionsv1.Message, error) {
	newest, err := store.Watermark(ctx, id)
	if err != nil || newest != row {
		return nil, err
	}
	messages, err := store.Messages(ctx, id, sessions.Model)
	if err != nil {
		return nil, err
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].GetId() == row {
			return messages[i], nil
		}
	}
	return nil, nil
}

// adopt binds a pre-landed background result row to the turn's user message, or deactivates it if withheld by hooks.
func (a *Agent) adopt(store sessions.Store, r *run, landed, message *sessionsv1.Message) (bool, error) {
	id := r.sessionID()
	if message.GetText() == withheldPrompt {
		r.mu.Lock()
		r.landed = nil
		r.mu.Unlock()
		if _, err := store.Deactivate(a.ctx, id, landed.GetId()); err != nil {
			return false, err
		}
		return false, nil
	}
	if strings.ToValidUTF8(message.GetText(), "�") != landed.GetText() {
		return false, nil
	}
	if sent := message.GetSent(); sent != "" && sent != landed.GetSent() {
		// Persist wrapped model content through the active receipt stream when present.
		var err error
		if stream := r.writesThrough(); stream != nil {
			_, _, err = receipted(a.ctx, store, stream, func() (int, error) {
				return workers.SetMessageAPIContent(a.ctx, stream, landed.GetId(), landed.GetText(), sent)
			})
		} else {
			_, err = store.SetSent(a.ctx, id, landed.GetId(), landed.GetText(), sent)
		}
		if err != nil {
			return false, err
		}
	}
	message.Id, message.Uid, message.Time, message.Version, message.Once = landed.GetId(), landed.GetUid(), landed.GetTime(), landed.GetVersion(),
		landed.GetOnce()
	r.mu.Lock()
	r.landed = nil
	r.text.Reset()
	r.reasoning.Reset()
	r.shown = max(r.shown, message.GetId())
	r.mu.Unlock()
	return true, nil
}

// shedCheckpoints prunes older provider compaction checkpoints superseded by the new assistant reply.
func (a *Agent) shedCheckpoints(store sessions.Store, r *run, message *sessionsv1.Message) {
	if message.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || message.GetId() <= 0 {
		return
	}
	for key, carrier := range message.GetCarriers() {
		shedder := a.transports.Shedder(key, carrier)
		if shedder == nil {
			continue
		}
		shed := func(old []byte) ([]byte, bool) { return shedder.Shed(key, carrier, old) }
		if _, err := store.ShedCarriers(a.ctx, r.sessionID(), message.GetId(), key, shed); err != nil {
			log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not prune superseded provider compaction checkpoints")
		}
	}
}

func (r *run) delta(text, reasoning string) {
	r.mu.Lock()
	r.text.WriteString(text)
	r.reasoning.WriteString(reasoning)
	r.publish(deltaEvent(text, reasoning))
	c := r.child
	r.mu.Unlock()
	c.streamed(text, reasoning)
}

// restart clears buffered stream text and notifies watchers to reset the active reply.
func (r *run) restart() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.text.Reset()
	r.reasoning.Reset()
	r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Delta{Delta: &agentv1.Delta{Restart: true}}})
}

// publish sends event to all watchers under r.mu, buffering for window clients and dropping slow non-window watchers.
func (r *run) publish(event *agentv1.WatchResponse) {
	// Suppress events during muted diagnostic turns (muted.go).
	if r.muted && mutes(event) {
		return
	}
	// Hold back or rewrite what watchers must not see as it was written (shown.go).
	if event = r.presented(event); event == nil {
		return
	}
	if r.sequencer != nil {
		event = r.sequencer.stamp(r, event)
	}
	for events, behind := range r.watchers {
		if behind != nil {
			behind.add(event)
			continue
		}
		select {
		case events <- event:
		default:
			delete(r.watchers, events)
			close(events)
		}
	}
	// Notify active-session listings when displayed fields change.
	switch event.GetEvent().(type) {
	case *agentv1.WatchResponse_Busy, *agentv1.WatchResponse_State, *agentv1.WatchResponse_Approvals, *agentv1.WatchResponse_Questions,
		*agentv1.WatchResponse_Activity, *agentv1.WatchResponse_Continued, *agentv1.WatchResponse_Title, *agentv1.WatchResponse_Queue,
		*agentv1.WatchResponse_Exhausted:
		if r.stir != nil {
			r.stir()
		}
	}
	// Send what the event brings with it, such as the task list a tool result wrote (shown.go).
	for _, more := range r.entailed(event) {
		r.publish(more)
	}
}

// notify appends a notice after the last shown message, queues it for store persistence, and publishes it to watchers. Requires r.mu.
func (a *Agent) notify(r *run, text string) {
	a.noteAs(r, text, noticeEvent(text))
}

// noteAs keeps text among the session's notices like notify, and publishes event for it to watchers, so a notice that marks a state
// reaches them typed (stopped.go). Requires r.mu.
func (a *Agent) noteAs(r *run, text string, event *agentv1.WatchResponse) {
	// Suppress notices during muted diagnostic turns.
	if r.muted && mutes(event) {
		return
	}
	after, id := r.shown, r.sessionID()
	r.notices = append(r.notices, notice{after: after, text: text})
	if !r.reading && id != "" {
		a.writeIn(r, &r.noting, func(ctx context.Context, store sessions.Store) {
			if err := store.Note(ctx, id, after, text); err != nil {
				log.Debug().Str("session", id).Err(err).Msg("Could not store session notice")
			}
		})
	}
	r.publish(event)
}

// noticesOf loads stored notices for the session, returning nil if unreadable.
func noticesOf(ctx context.Context, store sessions.Store, id string) []notice {
	stored, err := store.Notes(ctx, id)
	if err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Could not read stored session notices")
		return nil
	}
	out := make([]notice, len(stored))
	for i, note := range stored {
		out[i] = notice{after: note.After, text: note.Text}
	}
	return out
}

// forget clamps notice positions after rewinding the transcript to kept. Requires r.mu.
func (r *run) forget(kept int64) {
	for i := range r.notices {
		r.notices[i].after = min(r.notices[i].after, kept)
	}
	r.shown = min(r.shown, kept)
}

// showMessage applies transcript display projection and tool argument redaction, and labels tool calls in English. An event is
// published once for every watcher, and each watcher is handed it with the labels in its own language (worded).
func (a *Agent) showMessage(cfg *config.Config, message *sessionsv1.Message) *sessionsv1.Message {
	if message == nil {
		return message
	}
	message = sessionsserver.Projection(cfg, a.sessions)(message)
	if a.tools != nil {
		// A tool result is typed from the whole stored result, before the event cuts it down.
		message = a.tools.Show(cfg, message)
	}
	// Cut arguments, results and typed results too large for a live event, while the stored transcript keeps them whole (shown.go).
	message = boundedMessage(message)
	if a.tools == nil {
		return message
	}
	return sessionsserver.Labelled(lang.English(), a.tools, message)
}

// worded returns event with the tool labels of the message it carries in the language said, or event itself when it carries no
// tool call. The published event is shared by every watcher and is never changed.
func (a *Agent) worded(said *lang.Language, event *agentv1.WatchResponse) *agentv1.WatchResponse {
	switch carried := event.GetEvent().(type) {
	case *agentv1.WatchResponse_Message:
		if labelled := sessionsserver.Labelled(said, a.tools, carried.Message); labelled != carried.Message {
			return &agentv1.WatchResponse{Sequence: event.GetSequence(), Event: &agentv1.WatchResponse_Message{Message: labelled}}
		}
	case *agentv1.WatchResponse_Changed:
		if labelled := sessionsserver.Labelled(said, a.tools, carried.Changed); labelled != carried.Changed {
			return &agentv1.WatchResponse{Sequence: event.GetSequence(), Event: &agentv1.WatchResponse_Changed{Changed: labelled}}
		}
	case *agentv1.WatchResponse_Noted:
		// An acknowledgement of input taken while a reply runs is said in the watcher's language.
		if words := takenWords(said, carried.Noted.GetKind(), carried.Noted.GetSteered()); words != "" && words != carried.Noted.GetText() {
			notice := proto.CloneOf(carried.Noted)
			notice.Text = words
			return &agentv1.WatchResponse{Sequence: event.GetSequence(), Event: &agentv1.WatchResponse_Noted{Noted: notice}}
		}
	case *agentv1.WatchResponse_Stopped:
		// A stop icebath did not make by stopping itself says so in the watcher's language.
		if stopped := carried.Stopped; !haltedByIcebath(stopped.GetCause()) {
			if words := stoppedWords(said); words != stopped.GetNotice() {
				told := proto.CloneOf(stopped)
				told.Notice = words
				return &agentv1.WatchResponse{Sequence: event.GetSequence(), Event: &agentv1.WatchResponse_Stopped{Stopped: told}}
			}
		}
	}
	return event
}

// reader returns the language the caller of ctx reads session events in when their tool labels have to be put into it, which is
// any language but the English they are published in.
func reader(ctx context.Context) (*lang.Language, bool) {
	said, ok := lang.Spoken(ctx)
	return said, ok && said.ID() != lang.English().ID()
}

// wordedAll returns events with their tool labels in the language of the caller of ctx, as a new slice when any label changes.
func (a *Agent) wordedAll(ctx context.Context, events []*agentv1.WatchResponse) []*agentv1.WatchResponse {
	said, ok := reader(ctx)
	if !ok || len(events) == 0 {
		return events
	}
	out := make([]*agentv1.WatchResponse, len(events))
	for i, event := range events {
		out[i] = a.worded(said, event)
	}
	return out
}

// spoken returns deliver handing each event to its watcher with the tool labels in the watcher's language.
func (a *Agent) spoken(ctx context.Context, deliver func(*agentv1.WatchResponse) error) func(*agentv1.WatchResponse) error {
	said, ok := reader(ctx)
	if !ok {
		return deliver
	}
	return func(event *agentv1.WatchResponse) error { return deliver(a.worded(said, event)) }
}

// watchExtensionMethods starts, the first time a client asks about extension methods, raising an "extensions" change signal
// whenever the methods extensions registered change, until the agent stops.
func (a *Agent) watchExtensionMethods() {
	if a.contract.methods == nil {
		return
	}
	a.extWatch.Do(func() {
		stop := a.contract.methods.Watch(func(profile string) {
			a.raise(hooks.Change{Topic: "extensions", Profile: profile})
		})
		context.AfterFunc(a.ctx, stop)
	})
}

func messageEvent(message *sessionsv1.Message) *agentv1.WatchResponse {
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Message{Message: message}}
}

func deltaEvent(text, reasoning string) *agentv1.WatchResponse {
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Delta{Delta: &agentv1.Delta{Text: text, Reasoning: reasoning}}}
}

// approvalsEvent builds a WatchResponse listing pending approval prompts.
func approvalsEvent(prompts []approvals.Prompt) *agentv1.WatchResponse {
	pending := make([]*agentv1.Approval, len(prompts))
	for i, p := range prompts {
		approval := &agentv1.Approval{Id: p.ID, Command: p.Command, Reason: p.Description, Keys: p.Keys, SmartDenied: p.SmartDenied, Title: p.Title,
			Deadline: timestamppb.New(p.Deadline)}
		for _, choice := range p.Choices {
			approval.Choices = append(approval.Choices, &agentv1.Choice{Value: choice.Value, Label: choice.Label})
		}
		for _, edit := range p.Edits {
			approval.Edits = append(approval.Edits, &agentv1.Edit{Path: edit.Path, Before: edit.Before, After: edit.After})
		}
		pending[i] = approval
	}
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Approvals{Approvals: &agentv1.Approvals{Pending: pending}}}
}

func noticeEvent(text string) *agentv1.WatchResponse {
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Notice{Notice: text}}
}

func busyEvent(busy bool) *agentv1.WatchResponse {
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Busy{Busy: busy}}
}

// snapshotEnd returns the event that ends an opening snapshot: busy says whether a reply ran as it was taken, and live whether the
// stream follows the session's run here rather than the stored session.
func snapshotEnd(busy, live bool) *agentv1.WatchResponse {
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_SnapshotEnd{SnapshotEnd: &agentv1.SnapshotEnd{Busy: busy, Live: live}}}
}

// deliver queues an external notice (such as a completed background task) for a separate turn and notifies watchers with its title.
// The turn runs as by (the chat sender who started the work, or the local user when zero) so background work never escalates permissions.
func (a *Agent) deliver(r *run, notice tools.Notice, by tools.Author) error {
	if !a.holds(r) {
		if noted, err := a.noteClosed(r, notice); noted || err != nil {
			return err
		}
	}
	// Read settings before acquiring r.mu since settings() locks r.mu.
	settings := a.settings(r)
	r.mu.Lock()
	defer r.mu.Unlock()
	// Diagnostic notice titles are hidden when quiet, while non-diagnostic notices show even during muted turns.
	if notice.Title != "" && !(notice.Diagnostic && a.quiet(settings, r.known)) {
		a.notifyLive(r, notice.Title)
	}
	if notice.Text == "" {
		return nil
	}
	r.pushNotice(queued{text: notice.Text, notice: true, started: approvals.StartedProcess, title: notice.Title, kind: notice.Kind,
		key: notice.Key, diagnostic: notice.Diagnostic, resumes: notice.Resumes, wakes: notice.Wakes, beat: notice.Beat,
		dataUse: notice.DataUse, byline: byline{author: by}})
	return a.kick(r)
}

// noteClosed records an external notice in the transcript of an ended non-compacted session for its next turn.
func (a *Agent) noteClosed(r *run, notice tools.Notice) (bool, error) {
	if notice.Text == "" {
		return false, nil
	}
	store, err := a.store()
	if err != nil {
		return false, nil
	}
	id := r.sessionID()
	session, err := store.Get(a.ctx, id)
	if err != nil || session.GetEnded() == nil || session.GetEndReason() == sessions.EndCompression {
		return false, nil
	}
	key, err := sessions.CompletionKey(strs.Random(16))
	if err != nil {
		return false, err
	}
	note := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: notice.Text, Display: "hidden", DataUse: notice.DataUse}
	if notice.Diagnostic {
		note.Category = diagnosticRow
	}
	// Hide diagnostic notice titles when quiet.
	titled := notice.Title != "" && !(notice.Diagnostic && a.quiet(a.settings(r), session))
	// A finished process or delegation result is drawn as its card with the producer's line, as the live notice turn's row is, and any
	// other machinery row stays hidden and keeps its title as a separate notice.
	carded := titled && (notice.Kind == noticeCompletion || notice.Kind == noticeDelegation)
	if carded {
		note.Display, note.Shown = noticeDisplay(notice.Kind, notice.Title), notice.Title
	}
	row, _, err := store.AppendOnce(a.ctx, id, key, note)
	if err != nil {
		log.Debug().Str("session", id).Err(err).Msg("Could not persist notice for ended session, deferred to next run")
		return false, nil
	}
	if titled && !carded {
		if err := store.Note(a.ctx, id, row, notice.Title); err != nil {
			log.Debug().Str("session", id).Err(err).Msg("Could not store notice title for ended session")
		}
	}
	return true, nil
}

// deliverOwed queues a claimed background delegation result for delivery, holding late results in the queue for manual send.
func (a *Agent) deliverOwed(r *run, c claimed) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !a.holds(r) {
		return connect.NewError(connect.CodeFailedPrecondition, "This process no longer runs the session.")
	}
	// The result title is announced even during muted turns.
	switch {
	case c.late && c.explain:
		a.notifyLive(r, c.title+" "+lateResult)
	case c.announce:
		a.notifyLive(r, c.title)
	}
	result := queued{text: c.message, notice: true, owed: c.id, title: c.title, late: c.late, started: approvals.StartedDelegation,
		kind: noticeDelegation, resumes: c.resumes, wakes: c.wakes, dataUse: c.dataUse, byline: byline{author: c.by}}
	// Results that arrive together for the session start one turn (delegation.go).
	if c.late || !r.batched(result) {
		r.pushNotice(result)
	}
	if c.late {
		r.publishQueue()
		return nil
	}
	return a.kick(r)
}

// lateResult explains how to send a held late background result.
const lateResult = "Its result was not sent to the agent automatically. It goes with your next message, or /queue send sends it now."

// holdBack returns a failed background delegation result to the queue as late, or back to the ledger if the run was released.
func (a *Agent) holdBack(r *run, q queued) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !a.holds(r) {
		a.async.giveBack(q.delegations())
		return
	}
	q.late = true
	r.place(q)
	a.notify(r, "A background result is back in the queue because its reply failed. It goes with your next message, or /queue send sends it now.")
	r.publishQueue()
}
