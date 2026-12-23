package runner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/silence"
	runnerconfig "github.com/lotekrelay/icebath/v2/internal/runner/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Request configures an unattended run.
type Request struct {
	// Profile selects the target profile, defaulting to the active profile when empty.
	Profile string
	// Source identifies the registered feature source starting the run, and Origin identifies the item within that source (such as a job ID).
	Source, Origin string
	// Title is the user-visible run label and default title for any new session.
	Title string
	// Session selects an existing profile session. When empty, a new session is created in Directory, From's directory, or the profile default.
	Session   string
	Directory string
	// From forks a new session from an existing profile session instead of starting fresh.
	From string
	// FromLimit caps the characters copied from the forked session (keeping the newest messages), or zero for unlimited.
	FromLimit int
	// Parent links a newly created session as a child of an existing profile session (for example, /bg).
	Parent string
	// Text is the prompt sent to the agent, and Display overrides it in the transcript and session title.
	Text, Display string
	// Media attaches images passed to the model with the request.
	Media []*sessionsv1.Media
	// Author identifies the external sender (such as a relay bot), or zero when initiated by icebath or the local user.
	Author tools.Author
	// Asked identifies the originating session (for example, the session that launched a batch or
	// background task) used to evaluate Author's chat command permissions, or empty for this session.
	Asked string
	// Instructions appends run-specific instructions to the session prompt (persisted on new sessions, turn-only on existing sessions).
	Instructions string
	// Prefill specifies a JSON file of role/content messages prepended to each model call (persisted on new sessions, turn-only on existing sessions).
	Prefill string
	// Watch receives real-time session steps synchronously on the driving goroutine and must return promptly.
	Watch func(step Step)
	// Model, Provider, and Effort override session defaults (persisted on new sessions, turn-only on existing sessions).
	Model, Provider, Effort string
	// Speed selects the provider service tier (normal, slow, fast, or ultrafast), scoped like Model.
	Speed string
	// Toolsets restricts available toolsets when Restricted is true (an empty slice allows zero toolsets).
	Toolsets   []string
	Restricted bool
	// Skills lists skills loaded into the session prompt (persisted on new sessions, turn-only on existing sessions).
	Skills []string
	// Settings overrides profile settings by key (persisted on new sessions, turn-only on existing sessions).
	Settings map[string]any
	// Steps caps model calls per reply, defaulting to the session limit when zero (scoped like Model).
	Steps int
	// Scope wraps the reply context (for example, attaching review-mode metadata).
	Scope func(ctx context.Context) context.Context
	// Unattended aborts replies that pause for interactive prompts, releases created sessions on exit, and applies source-level approval rules.
	Unattended bool
	// Finite instructs the agent to wait for background processes it starts rather than reporting their completion later.
	Finite bool
	// Hidden excludes newly created sessions from session pickers (for example, kanban worker sessions). Existing sessions are unaffected.
	Hidden bool
	// Worker specifies the turn execution kind (workers.Kind: cron, kanban, or compute when empty). Child executions cannot come from runs.
	Worker string
	// Principal identifies the admission principal (defaulting to the run source when empty).
	Principal authority.Principal
	// RequestID deduplicates message admission, and a new ID is generated if empty.
	RequestID string
	// Hosted validates room membership inside message admission for room replies, or nil outside rooms.
	Hosted authority.MemberGuard
	// WhenIdle executes the request only if the target session has no active reply, returning ErrBusy otherwise.
	WhenIdle bool
	// Deliver lists comma-separated target addresses for replies, and Failure lists target addresses for failure notices.
	Deliver, Failure string
	// Mirror asks chat targets to also add the run's delivered reply to the receiving chat's conversation: true always, false never, nil
	// as each target's own settings decide (Delivery.Mirror). Failure notices are never mirrored.
	Mirror *bool
	// Promised lists comma-separated addresses that the caller will deliver externally so the agent does not duplicate delivery.
	Promised string
	// Limit caps total run duration independently of the idle timeout (zero disables the total limit).
	Limit time.Duration
	// Idle overrides the profile inactivity timeout (zero uses the profile default, and negative disables it).
	Idle time.Duration
	// Rerun fails immediately on pre-answer provider errors so the caller can manage outage retries centrally.
	Rerun bool
	// Pinned prevents falling back to profile fallback models if the requested model/provider fails.
	Pinned bool
	// Attempt is the 1-based attempt counter, incremented when an interrupted run is recovered.
	Attempt int
	// Occurrence is the scheduled timestamp served by this run, or zero for non-scheduled runs.
	Occurrence time.Time
	// Events lists source-chosen external trigger keys (such as a replayed webhook event or queued
	// run-now trigger) recorded in the ledger so a source restarting mid-dispatch can detect the
	// existing run via Query.Event instead of starting a duplicate. Empty for most runs.
	Events []string
	// Quiet asks the session's linked chats to show only the final reply of the run's turn, without typing, progress, drafts, reasoning,
	// or activity notices. Approvals, questions, and failures still show.
	Quiet bool
	// Launch holds the session overrides a client gave with the run. They apply as they apply to a message a client sends: they are
	// kept on the session the run sends to, new or existing.
	Launch Launch
	// Yolo skips approval prompts for the rest of the session the run sends to, as a client's send with yolo does.
	Yolo bool
	// Prepare runs before the agent to transform the prompt or return a direct Reply (skipping the agent entirely).
	Prepare func(ctx context.Context, run *Run) (text string, done *Reply, err error)
}

// Reply summarizes the outcome of a run's turn in its session.
type Reply struct {
	// Session is the final session ID after any continuations, defaulting to the run's current session when omitted by the driver.
	Session string `json:"session,omitempty"`
	// Text is the final reply text, or empty if none.
	Text string `json:"text,omitempty"`
	// Failure is the failure message, or empty on success.
	Failure string `json:"failure,omitempty"`
	// Stopped reports that the reply was canceled before completion.
	Stopped bool `json:"stopped,omitempty"`
	// Waiting reports that the reply stopped because it required interactive user input in an unattended run.
	Waiting bool `json:"waiting,omitempty"`
	// Quiet reports that the run produced nothing to deliver (for example, a silent check or explained non-answer).
	Quiet bool `json:"quiet,omitempty"`
	// Cause is the provider.ErrorKind (such as rate_limit or auth) on provider failures.
	Cause string `json:"cause,omitempty"`
	// Provider identifies the failing provider, and Resets gives its retry-after timestamp when known.
	Provider string    `json:"provider,omitempty"`
	Resets   time.Time `json:"resets,omitzero"`
	// Answered counts model calls that returned a response.
	Answered int `json:"answered,omitempty"`
	// Exhausted reports that the reply hit its step budget and was asked to summarize.
	Exhausted bool `json:"exhausted,omitempty"`
	// Halt is the host Halt* reason if stopped by the runner, or empty otherwise.
	Halt string `json:"halt,omitempty"`
	// Unstarted reports that the run stopped while it waited for its turn, before it prepared or sent anything, so nothing it would do
	// happened and a scheduler may serve its occurrence again.
	Unstarted bool `json:"unstarted,omitempty"`
	// Abandoned reports that the run was asked to stop and did not wind down within the stop grace, so the runner stopped waiting for it
	// and whether it finished its work is unknown.
	Abandoned bool `json:"abandoned,omitempty"`
	// Turn is the turn ID, and Row is the stored user-message row ID (zero if no user message was stored).
	Turn string `json:"turn,omitempty"`
	Row  int64  `json:"row,omitempty"`
	// Reason is the failure or turn termination code (such as rate_limit or truncated).
	Reason string `json:"reason,omitempty"`
	// Retryable reports whether retrying the request may succeed.
	Retryable bool `json:"retryable,omitempty"`
	// Explained reports that Text only explains why the turn failed rather than providing a deliverable result.
	Explained bool `json:"explained,omitempty"`
	// Budget is the step limit reached when Exhausted is true, or zero otherwise.
	Budget int `json:"budget,omitempty"`
	// Attempted and Refused count the tool calls the reply's turn attempted and the ones refused before they ran (by a plugin hook,
	// guardrail, scope, terminal guard, or approval policy), and RefusedNames lists the refused tools, oldest first.
	Attempted    int      `json:"attempted,omitempty"`
	Refused      int      `json:"refused,omitempty"`
	RefusedNames []string `json:"refused_names,omitempty"`
	// Stored is the session-store fault cause (fault.Cause, such as "locked") when the turn failed persisting the session, or empty.
	Stored string `json:"stored,omitempty"`
	// Used is what the run's own model calls used across every session it continued into, without what the session used before it.
	// Helpers is what the helper tasks it started used, by task, and HelpersTotal their sum. Tier is the service tier the session runs
	// on, such as "fast", or empty for the standard one.
	Used         Usage            `json:"used,omitzero"`
	Helpers      map[string]Usage `json:"helpers,omitempty"`
	HelpersTotal Usage            `json:"helpers_total,omitzero"`
	Tier         string           `json:"tier,omitempty"`
}

// Usage counts what a run used: tokens by kind, model calls, and the estimated cost in US dollars with how sure it is and where its
// prices came from.
type Usage struct {
	Input      int64   `json:"input,omitempty"`
	Output     int64   `json:"output,omitempty"`
	CacheRead  int64   `json:"cache_read,omitempty"`
	CacheWrite int64   `json:"cache_write,omitempty"`
	Reasoning  int64   `json:"reasoning,omitempty"`
	Calls      int64   `json:"api_calls,omitempty"`
	Cost       float64 `json:"estimated_cost,omitempty"`
	CostStatus string  `json:"cost_status,omitempty"`
	CostSource string  `json:"cost_source,omitempty"`
}

// Launch is the session overrides of a run, each unset when nil: the skills preloaded into the prompt, the most model calls per reply,
// the seconds a reply may run before the agent is asked to wrap up, and whether the prompt names the session ID, leaves out project
// rules, ignores the settings file, turns every customization off, and snapshots files before edits.
type Launch struct {
	Skills           []string `json:"skills,omitempty"`
	MaxTurns         *int     `json:"max_turns,omitempty"`
	RunBudget        *float64 `json:"run_budget,omitempty"`
	PassSessionID    *bool    `json:"pass_session_id,omitempty"`
	IgnoreRules      *bool    `json:"ignore_rules,omitempty"`
	IgnoreUserConfig *bool    `json:"ignore_user_config,omitempty"`
	SafeMode         *bool    `json:"safe_mode,omitempty"`
	Checkpoints      *bool    `json:"checkpoints,omitempty"`
}

// Step represents a single incremental event emitted while a run's session replies.
type Step struct {
	// Delta and Reasoning append reply text and reasoning, and Restart clears accumulated reply text first.
	Delta, Reasoning string
	Restart          bool
	// Message is a persisted assistant tool-call or tool-result message.
	Message *sessionsv1.Message
	// Progress reports incremental progress from a running tool.
	Progress *Progress
	// Approvals lists pending approval prompts (oldest first), and Prompted marks an approvals state update.
	Approvals []Approval
	Prompted  bool
	// Questions stores pending user questions (nil when cleared), and Asked marks a questions state update.
	Questions *Questions
	Asked     bool
	// Continued is the new session ID after context compression.
	Continued string
	// Notice contains side-channel status or failure information.
	Notice string
	// DataUse lists data-retention tags (such as zero_retention) associated with content read so far.
	DataUse []string
}

// Progress reports incremental progress for a tool call.
type Progress struct {
	Call, Tool, Message string
	Done                float64
	Total               *float64
}

// Approval describes a pending command or action approval prompt.
type Approval struct {
	ID                     string
	Command, Reason, Title string
	Choices                []Choice
	Deadline               time.Time
}

// Choice represents an answer option for an Approval prompt.
type Choice struct {
	Value, Label string
}

// Questions represents a set of pending questions from the agent or an extension.
type Questions struct {
	ID        string
	Questions []Question
	// From identifies the asking extension in user-facing text, or empty when asked by the agent.
	From string
}

// Question represents a single question with optional multiple-choice answers.
type Question struct {
	ID, Text string
	Choices  []string
	Multi    bool
	Secret   bool
}

// Silent is the sentinel response indicating no new output to deliver.
const Silent = silence.Marker

// IsSilent reports whether answer is the agent choosing to send nothing, by the loose rule for runs nobody watches: the marker in any
// of its translated, drifted, fenced, noted or slightly damaged forms.
func IsSilent(answer string) bool {
	return silence.Autonomous(answer)
}

// Run lifecycle states. Left indicates an exited process's active run awaiting recovery, and Interrupted indicates an unrecovered exit.
const (
	Waiting     = "waiting"
	Running     = "running"
	Left        = "left"
	Done        = "done"
	Failed      = "failed"
	Stopped     = "stopped"
	Interrupted = "interrupted"
)

// Halt reason constants explaining why the runner stopped a run.
const (
	// HaltAsked indicates cancellation by a user or caller via Cancel or CancelOf.
	HaltAsked = "asked"
	// HaltLimit indicates the run exceeded Request.Limit.
	HaltLimit = "limit"
	// HaltIdle indicates the run exceeded its inactivity timeout.
	HaltIdle = "idle"
	// HaltShutdown indicates icebath shut down.
	HaltShutdown = "shutdown"
	// HaltProfile indicates the profile directory was moved or deleted.
	HaltProfile = "profile"
	// HaltSession indicates the run's session was deleted.
	HaltSession = "session"
	// HaltCut indicates the owning icebath process exited unexpectedly mid-run.
	HaltCut = "cut"
)

// Run tracks a single executing or queued unattended run.
type Run struct {
	Request
	ID      string
	Started time.Time
	Ended   time.Time
	State   string
	Reply   Reply
	// Sent tracks delivery status for each target address in attempt order.
	Sent []*Sending

	ctx     context.Context
	cancel  context.CancelFunc
	mu      sync.Mutex
	touched time.Time
	why     string
	// halt is the Halt* reason set when stopped by the runner.
	halt string
	// current is the active session ID after creation or compression continuations, and entered records every session entered by the run.
	current string
	entered []string
	// held releases the cross-process live run lock, and place releases the profile concurrency slot lock.
	held, place func()
	// host is the owning Runner.
	host *Runner
	// saving serializes disk writes to prevent stale delivery updates from overwriting newer state, and kept tracks history retention.
	saving sync.Mutex
	kept   bool
	// unhook detaches the shutdown cancellation hook when the run ends.
	unhook func() bool
	// driven closes once drive finishes and saves the run's final record, and over closes once drive and any completion callback finish.
	driven chan struct{}
	over   chan struct{}
	// asked preserves the original Request before runner restrictions are applied for recovery.
	asked Request
	// try is the ledger attempt ID, and beat records the last persisted heartbeat timestamp.
	try  string
	beat time.Time
	// exit and exited record the subprocess exit code from Prepare or scripts.
	exit   int
	exited bool
	// used snapshots initial token/cost usage per session so ledger accounting records only run deltas.
	used map[string]spent
	// Left indicates icebath stopped mid-run and left the run for recovery on startup rather than finalizing it here.
	left bool
	// frozen snapshots the delivery targets when the run opened, for Execution.Deliver, and apps the chat apps they reach, for
	// Execution.Apps.
	frozen, apps []string
}

// In updates the run's current session, persisting the live record and ledger attempt when it changes.
func (run *Run) In(session string) {
	run.mu.Lock()
	was := cmp.Or(run.current, run.Session)
	run.current = session
	if session != "" && !slices.Contains(run.entered, session) {
		run.entered = append(run.entered, session)
	}
	now := cmp.Or(run.current, run.Session)
	run.mu.Unlock()
	if now != was && run.host != nil {
		run.host.save(run)
		run.host.placed(run)
	}
}

// Current returns the run's current session: the requested session until the run moves to another session.
func (run *Run) Current() string {
	run.mu.Lock()
	defer run.mu.Unlock()
	return cmp.Or(run.current, run.Session)
}

// Touch records that the run moved, which resets its idle limit.
func (run *Run) Touch() {
	run.mu.Lock()
	run.touched = time.Now()
	run.mu.Unlock()
}

func (run *Run) idle() time.Duration {
	run.mu.Lock()
	defer run.mu.Unlock()
	return time.Since(run.touched)
}

// stop stops the run with the reason and the Halt kind, preserving the first stop's reason and kind.
func (run *Run) stop(halt, why string) {
	run.mu.Lock()
	run.why = cmp.Or(run.why, why)
	run.halt = cmp.Or(run.halt, halt)
	run.mu.Unlock()
	run.cancel()
}

// Why returns why the run was stopped. It is empty when nothing stopped the run.
func (run *Run) Why() string {
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.why
}

// halted returns why the run was stopped and the stop kind. Both are empty when nothing stopped the run.
func (run *Run) halted() (why, halt string) {
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.why, run.halt
}

// Refusals of starting and stopping runs: ErrBusy for a session busy with a reply, ErrUnknown (NotFound) for a run no icebath process
// runs for the profile, and ErrStopping for a run asked to start while icebath stops.
var (
	ErrBusy     = errors.New("The session is busy with a reply.")
	ErrUnknown  = connect.NewError(connect.CodeNotFound, "That run is not active: it ended, or no icebath process runs it for this profile.")
	ErrStopping = errors.New("icebath is stopping, so the run did not start.")
)

// shutdown is the reason that an active run stops when icebath stops.
const shutdown = "icebath stopped, so the run was stopped."

// watchEvery is how often an active run checks whether it went past its limits or another icebath stopped it.
const watchEvery = 5 * time.Second

// placeWait is how often a run that waits for a slot under its profile limit checks again for a slot that another icebath released.
const placeWait = 2 * time.Second

// runKinds are the execution kinds that a run's turn can have. workers.KindChild is not one of them, because a child execution is
// reserved by its parent and never comes from a run.
var runKinds = []workers.Kind{workers.KindCompute, workers.KindCron, workers.KindKanban}

// Run runs the request through to its reply and delivers the reply where the request asks. It waits for a slot under the profile limit,
// makes a session when the request has no session, follows the run while it runs and records it with the ended runs.
func (r *Runner) Run(ctx context.Context, request Request) (*Run, error) {
	run, err := r.begin(ctx, request)
	if err != nil {
		return nil, err
	}
	r.complete(run, nil)
	if run.leftCut() {
		return run, ErrLeft
	}
	return run, nil
}

// ErrLeft indicates Run returned before completion because icebath shut down and left the run for recovery on the next startup.
var ErrLeft = errors.New("icebath stopped during the run. The next process on this machine will resume it.")

// Dispatch starts the request asynchronously, delivering its reply on completion and invoking ended if non-nil.
func (r *Runner) Dispatch(ctx context.Context, request Request, ended func(run *Run)) (*Run, error) {
	run, err := r.begin(ctx, request)
	if err != nil {
		return nil, err
	}
	r.background(func() {
		r.complete(run, ended)
	})
	return run, nil
}

// complete drives run, invokes ended when provided and the run was not left for recovery, and closes run.over afterward.
func (r *Runner) complete(run *Run, ended func(run *Run)) {
	defer close(run.over)
	r.drive(run)
	// Runs left for recovery on shutdown are finalized by the recovering instance rather than here.
	if ended != nil && !run.leftCut() {
		ended(run)
	}
}

// begin validates request and registers the run as waiting for a concurrency slot.
func (r *Runner) begin(ctx context.Context, request Request) (*Run, error) {
	return r.open(ctx, request, "", nil)
}

// open validates request, acquires or adopts the run lock, and records the claimed attempt in the ledger.
func (r *Runner) open(ctx context.Context, request Request, id string, held func()) (*Run, error) {
	if r.ctx.Err() != nil {
		return nil, ErrStopping
	}
	driver, driven := r.Driver()
	if !driven && request.Prepare == nil {
		return nil, ErrNoDriver
	}
	if strings.TrimSpace(request.Text) == "" && request.Prepare == nil {
		return nil, errors.New("The run has no prompt to send to the agent.")
	}
	if request.Source == "" {
		return nil, errors.New("A run must specify a source.")
	}
	if request.Worker != "" && !slices.Contains(runKinds, workers.Kind(request.Worker)) {
		return nil, fmt.Errorf("Invalid run worker kind %q; expected cron, kanban, or compute.", request.Worker)
	}
	if request.Profile == "" {
		return nil, errors.New("A run requires a profile.")
	}
	if !r.config.Exists(request.Profile) {
		return nil, fmt.Errorf("Profile %s does not exist, so the run did not start.", request.Profile)
	}
	// Reject unparseable profile configs upfront because unattended runs cannot prompt for repair.
	if err := r.config.In(request.Profile).Parseable(); err != nil {
		return nil, err
	}
	for _, session := range []string{request.Session, request.From} {
		if err := r.owns(ctx, request.Profile, session); err != nil {
			return nil, err
		}
	}
	// Runs without an agent driver (such as standalone scripts) do not check session idleness.
	if driven && request.WhenIdle && request.Session != "" && !driver.Idle(request.Session) {
		return nil, ErrBusy
	}
	request.Attempt = max(request.Attempt, 1)
	// Sanitize untrusted author metadata before passing it to the turn.
	request.Author, _ = tools.CleanAuthor(request.Author.ID, request.Author.Name, request.Author.Bot, request.Author.Hops, "")
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	var entered []string
	if request.Session != "" {
		entered = []string{request.Session}
	}
	run := &Run{Request: request, ID: cmp.Or(id, strs.Random(12)), Started: time.Now(), State: Waiting, cancel: cancel, touched: time.Now(),
		entered: entered, host: r, driven: make(chan struct{}), over: make(chan struct{}), asked: request}
	run.ctx = bound(context.WithValue(runCtx, runKey{}, run), run)
	run.unhook = context.AfterFunc(r.ctx, func() { run.stop(HaltShutdown, shutdown) })
	run.Settings = r.restrict(run)
	// The run's reply carries its identity, so hooks, tools and plugins acting for the run can tell which run they serve.
	r.freeze(run)
	scope := run.Scope
	run.Scope = func(ctx context.Context) context.Context {
		ctx = bound(ctx, run)
		if scope != nil {
			ctx = scope(ctx)
		}
		return ctx
	}
	if held == nil {
		taken, ok, err := fsx.TryLock(r.livePath(run.Profile, run.ID, lockExt))
		if err == nil && !ok {
			err = errors.New("another icebath process owns the lock")
		}
		if err != nil {
			run.unhook()
			cancel()
			return nil, fmt.Errorf("Failed to lock run record in profile folder: %v.", err)
		}
		held = taken
	}
	run.held = held
	r.mu.Lock()
	r.live[run.ID] = run
	r.mu.Unlock()
	r.save(run)
	r.claimedRun(run)
	return run, nil
}

// owns verifies that session exists and belongs to profile, returning nil if session is empty.
func (r *Runner) owns(ctx context.Context, profile, session string) error {
	if session == "" {
		return nil
	}
	store, err := r.Store(r.Settings(profile))
	if err != nil {
		return err
	}
	found, err := store.Get(ctx, session)
	switch {
	case errors.Is(err, sessions.ErrNotFound):
		return fmt.Errorf("Session %s does not exist, so the run did not start.", session)
	case err != nil:
		return err
	case found.GetProfile() != profile:
		return fmt.Errorf("Session %s belongs to another profile, so the run did not start.", session)
	}
	return nil
}

// restrict returns the run's settings. A run that lists toolsets limits its session to those toolsets instead of the toolsets for its
// place, and the tools host resolves the composites and single tools among them the same way it does for every place.
func (r *Runner) restrict(run *Run) map[string]any {
	values := map[string]any{}
	for key, value := range run.Settings {
		values[key] = value
	}
	if !run.Restricted {
		return values
	}
	held := make([]any, len(run.Toolsets))
	for i, name := range run.Toolsets {
		held[i] = name
	}
	values[toolsconfig.Held], values[toolsconfig.Only] = true, held
	return values
}

// drive waits for the run's slot, drives the run to its end, records it and delivers its reply.
func (r *Runner) drive(run *Run) {
	defer close(run.driven)
	defer run.unhook()
	defer run.cancel()
	cfg := r.Settings(run.Profile)
	go r.watch(run, cfg)
	r.before(run)
	for {
		if !r.admit(run, cfg) {
			why, halt := run.halted()
			if why == "" || why == shutdown {
				why, halt = "icebath stopped before the run had its turn.", HaltShutdown
			}
			if halt != HaltShutdown || !r.leave(run, cfg) {
				r.finish(run, cfg, Reply{Stopped: true, Failure: why, Halt: halt, Unstarted: true})
			}
			return
		}
		r.mu.Lock()
		if r.closing {
			r.mu.Unlock()
			r.free(run)
			run.stop(HaltShutdown, shutdown)
			continue
		}
		run.State, run.Started = Running, time.Now()
		r.mu.Unlock()
		if r.Held(run.Profile) != "" {
			r.mu.Lock()
			run.State, run.Started = Waiting, time.Time{}
			closing := r.closing
			r.mu.Unlock()
			r.free(run)
			if closing {
				run.stop(HaltShutdown, shutdown)
			}
			continue
		}
		break
	}
	defer r.free(run)
	run.Touch()
	r.save(run)
	r.startedRun(run)
	reply := r.worked(run)
	if why, halt := run.halted(); why != "" && !reply.Abandoned {
		reply.Stopped, reply.Failure, reply.Halt = true, why, halt
	}
	// Save runs marked for recovery on shutdown instead of finalizing them now.
	if reply.Halt == HaltShutdown && r.leave(run, cfg) {
		return
	}
	r.finish(run, cfg, reply)
}

// stopGrace is how long a stopped run may take to wind down before the runner stops waiting for it.
const stopGrace = 2 * time.Minute

// worked returns the run's reply from work. A run asked to stop (past a limit, by a person, or by a profile or session change) whose work
// still has not returned stopGrace later is wedged: the runner stops waiting, books the attempt with its outcome unknown and releases the
// run's slot and lock, so its source can run again, as a run whose process died would be. The work is left to end on its own, and
// whatever it does after that is never booked or delivered.
func (r *Runner) worked(run *Run) Reply {
	done := make(chan Reply, 1)
	go func() { done <- r.work(run) }()
	select {
	case reply := <-done:
		return reply
	case <-run.ctx.Done():
	}
	grace := time.NewTimer(stopGrace)
	defer grace.Stop()
	select {
	case reply := <-done:
		return reply
	case <-grace.C:
	}
	why, halt := run.halted()
	log.Warn().Str("run", run.ID).Str("profile", run.Profile).Str("halt", halt).Msg("Run did not stop after it was asked to, so icebath " +
		"stopped waiting for it")
	return Reply{Session: run.Current(), Stopped: true, Halt: halt, Abandoned: true, Failure: strs.Filled(strs.Full(why),
		"The run was stopped.") + " It did not stop within " + strs.Span(stopGrace) + ", so icebath stopped waiting for it. Whether it " +
		"finished its work is unknown."}
}

// work prepares the run, then has the driver send its text and follow the reply.
func (r *Runner) work(run *Run) Reply {
	// Remote settings that can't be read now fail only this run. The next run asks again
	if err := r.config.In(run.Profile).Available(); err != nil {
		return Reply{Session: run.Session, Failure: err.Error()}
	}
	if run.Prepare != nil {
		text, done, err := run.Prepare(run.ctx, run)
		run.Touch()
		switch {
		case err != nil:
			return Reply{Session: run.Session, Failure: err.Error()}
		case done != nil:
			return *done
		case text != "":
			run.Text = text
		}
		if strings.TrimSpace(run.Text) == "" {
			return Reply{Failure: "The run has no prompt to send to the agent."}
		}
	}
	driver, ok := r.Driver()
	if !ok {
		return Reply{Failure: ErrNoDriver.Error()}
	}
	reply, err := driver.Drive(run.ctx, run)
	if err != nil {
		reply.Failure = cmp.Or(reply.Failure, err.Error())
	}
	return reply
}

// watch stops the run once it goes past its limit or its idle limit, or once another icebath asks it to stop.
func (r *Runner) watch(run *Run, cfg *config.Config) {
	idle := cfg.GetDuration(runnerconfig.Idle)
	if run.Idle != 0 {
		idle = run.Idle
	}
	tick := time.NewTicker(watchEvery)
	defer tick.Stop()
	for {
		select {
		case <-run.ctx.Done():
			return
		case <-tick.C:
		}
		if why, asked := r.asked(run.Profile, run.ID); asked {
			run.stop(HaltAsked, why)
			return
		}
		r.mu.Lock()
		running := run.State == Running
		r.mu.Unlock()
		switch {
		case !running:
		case run.Limit > 0 && time.Since(run.Started) > run.Limit:
			run.stop(HaltLimit, fmt.Sprintf("The run exceeded its %s time limit and was stopped.", strs.Span(run.Limit)))
		case idle > 0 && run.idle() > idle:
			run.stop(HaltIdle, fmt.Sprintf("The run made no progress for %s and was stopped.", strs.Span(idle)))
		}
		// Write heartbeats at most once per watch tick.
		if running {
			r.beatRun(run)
		}
	}
}

// admit acquires a concurrency slot lock under the profile directory, waiting until a slot opens or the profile is unpaused. Returns false
// if the run is stopped first.
func (r *Runner) admit(run *Run, cfg *config.Config) bool {
	for {
		// A stopped run takes no slot, also when one is free: drive stops a run it admitted while icebath closes and asks again, and a
		// slot handed out then would have it take and release the slot without end.
		if run.ctx.Err() != nil {
			return false
		}
		// Pause blocks queued runs until resumed.
		if !r.unheld(run.ctx, run.Profile) {
			return false
		}
		limit := cfg.GetInt(runnerconfig.MaxParallel)
		if limit <= 0 {
			return true
		}
		for n := range limit {
			release, ok, err := fsx.TryLock(filepath.Join(r.folder(run.Profile), "places", strconv.Itoa(n)+lockExt))
			if err != nil {
				log.Warn().Str("profile", run.Profile).Err(err).
					Msg("Failed to acquire concurrency slot lock, running without slot limit")
				return true
			}
			if ok {
				run.place = release
				return true
			}
		}
		r.mu.Lock()
		freed := r.freed
		r.mu.Unlock()
		select {
		case <-freed:
		case <-run.ctx.Done():
			return false
		case <-time.After(placeWait):
		}
	}
}

// free releases the run's concurrency slot lock and wakes waiting runs in this process.
func (r *Runner) free(run *Run) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if run.place != nil {
		run.place()
		run.place = nil
	}
	close(r.freed)
	r.freed = make(chan struct{})
}

// finish records the final run state and delivers replies or failure notices to configured targets.
func (r *Runner) finish(run *Run, cfg *config.Config, reply Reply) {
	state := Done
	switch {
	case reply.Stopped:
		state = Stopped
	case reply.Failure != "":
		state = Failed
	}
	// Treat explained non-answers the same as explicit silent responses.
	if state == Done && (IsSilent(reply.Text) || reply.Explained) {
		reply.Quiet = true
	}
	// Provide a default failure message when a session stops without an explicit reason.
	if state == Stopped && strings.TrimSpace(reply.Failure) == "" {
		reply.Failure = "The run was stopped before finishing."
	}
	// Default reply.Session to the run's active session so records, ledger, and deliveries stay consistent.
	reply.Session = cmp.Or(reply.Session, run.Current())
	r.mu.Lock()
	run.Reply, run.State, run.Ended = reply, state, time.Now()
	delete(r.live, run.ID)
	r.mu.Unlock()
	r.save(run)
	r.endedRun(run)
	r.trim(cfg)
	// The replies are queued while the live record still stands, so a process that exits at any point leaves either a receipt whose
	// replies the next process queues or replies already queued, never a finished run whose replies nobody sends.
	send := r.handOut(run, cfg)
	r.ended(run)
	r.endSession(run, cfg, state, reply)
	record := r.Record(run)
	r.followed(func(follower Follower) { follower.Ended(record) })
	send()
}

// Scheduled run session end reasons: a run that produced a final answer (a silent one counts) and one that ended without one.
const (
	EndScheduled  = "cron_complete"
	EndIncomplete = "cron_incomplete_no_output"
)

// sessionEndWait bounds ending a scheduled run's session, so a stalled session store never holds up the run's booking and delivery.
const sessionEndWait = 30 * time.Second

// endSession ends the session a scheduled run created for itself, booking whether the run produced a final answer, because the
// scheduler owns that session and nobody else ends it. A session the run was given, such as a job's attached session, stays open.
func (r *Runner) endSession(run *Run, cfg *config.Config, state string, reply Reply) {
	if run.Session != "" || !run.Unattended || run.Worker != string(workers.KindCron) || reply.Session == "" {
		return
	}
	reason := EndIncomplete
	if state == Done && (reply.Quiet || strings.TrimSpace(reply.Text) != "") {
		reason = EndScheduled
	}
	store, err := r.Store(cfg)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(run.ctx), sessionEndWait)
	defer cancel()
	if err := store.End(ctx, reply.Session, reason); err != nil {
		log.Debug().Str("run", run.ID).Str("session", reply.Session).Err(err).Msg("Failed to end the scheduled run's session")
		return
	}
	if reason == EndIncomplete {
		log.Warn().Str("run", run.ID).Str("session", reply.Session).Msg("Scheduled run's session ended without a final answer")
	}
}

// handOut queues the ended run's reply for its delivery targets, or its failure notice for its failure targets, and returns the send that
// makes their first tries once the caller has finished its own bookkeeping.
func (r *Runner) handOut(run *Run, cfg *config.Config) (send func()) {
	r.mu.Lock()
	state, reply := run.State, run.Reply
	r.mu.Unlock()
	var calls []*batch
	queue := func(addresses string, delivery Delivery) {
		call := &batch{id: strs.Random(12), profile: cfg.Profile(), run: run}
		if r.queue(call, cfg, addresses, delivery) {
			calls = append(calls, call)
		}
	}
	if run.Deliver != "" && state == Done && !reply.Quiet && strings.TrimSpace(reply.Text) != "" {
		queue(run.Deliver, Delivery{Title: run.Title, Text: reply.Text, Source: run.Source, Origin: run.Origin, Session: reply.Session,
			Mirror: run.Mirror})
	}
	if failure := cmp.Or(run.Failure, run.Deliver); state != Done && failure != "" {
		queue(failure, Delivery{Title: run.Title, Text: strs.Full(reply.Failure), Source: run.Source, Origin: run.Origin, Session: reply.Session,
			Failure: true})
	}
	return func() {
		for _, call := range calls {
			r.send(call, cfg)
		}
	}
}

// stopAsked is the reason a run stopped by a person reports when the request gives none.
const stopAsked = "You stopped the run."

// Cancel stops the profile's active run with the id, in this process or another.
func (r *Runner) Cancel(profile, id string) error {
	_, err := r.StopRun(profile, id, "")
	return err
}

// StopRun stops the profile's active run with the id, in this process or another, giving why as its reason (a generic reason when empty),
// and returns the run as it was when asked. A run already asked to stop keeps the first reason it was given.
func (r *Runner) StopRun(profile, id, why string) (Record, error) {
	if profile == "" {
		return Record{}, ErrUnknown
	}
	why = cmp.Or(strs.Full(strings.TrimSpace(why)), stopAsked)
	r.mu.Lock()
	run, ok := r.live[id]
	r.mu.Unlock()
	if ok && run.Profile == profile {
		record := r.Record(run)
		run.stop(HaltAsked, why)
		return record, nil
	}
	for _, record := range r.elsewhere(profile) {
		if record.ID == id {
			err := r.ask(profile, id, why)
			// A run left by an exited process is settled by the keeper, which books the stop as soon as it takes the run up.
			if err == nil && record.State == Left {
				r.nudge()
			}
			return record, err
		}
	}
	return Record{}, ErrUnknown
}

// Stopping says what a stop request did to record, the run as StopRun returned it: it stops here, the icebath process running it stops
// it at its next check, or, for a run its process left behind, it is booked as stopped instead of resuming.
func Stopping(record Record) string {
	switch {
	case record.State == Left:
		return "Stop requested. The icebath process that ran it exited, so it is booked as stopped, with your reason, instead of resuming."
	case record.PID != 0 && record.PID != os.Getpid():
		return "Stop requested. The icebath process running it stops it at its next check, within a few seconds."
	}
	return "The run is stopping."
}

// CancelOf stops the profile's active runs for the source and origin, for example a job's runs, in this icebath or another, and returns
// how many it stopped.
func (r *Runner) CancelOf(profile, source, origin, why string) int {
	return len(r.StopOf(profile, source, origin, why))
}

// StopOf stops the profile's active runs for the source and origin, in this icebath or another, and returns them as they were when
// asked. It returns nothing when no run of the origin is active, which is not an error: there was nothing to stop.
func (r *Runner) StopOf(profile, source, origin, why string) []Record {
	if profile == "" {
		return nil
	}
	why = cmp.Or(strings.TrimSpace(why), stopAsked)
	r.mu.Lock()
	var runs []*Run
	for _, run := range r.live {
		if run.Profile == profile && run.Source == source && run.Origin == origin {
			runs = append(runs, run)
		}
	}
	r.mu.Unlock()
	var stopped []Record
	for _, run := range runs {
		stopped = append(stopped, r.Record(run))
		run.stop(HaltAsked, why)
	}
	for _, record := range r.elsewhere(profile) {
		if record.Source == source && record.Origin == origin && r.ask(profile, record.ID, why) == nil {
			stopped = append(stopped, record)
			if record.State == Left {
				r.nudge()
			}
		}
	}
	return stopped
}

// Promised returns a comma list with the addresses that will receive the reply from the active run in the session once it ends. It returns
// an empty string when no run in this icebath is active there, or when the run delivers its reply nowhere.
func (r *Runner) Promised(session string) string {
	if session == "" {
		return ""
	}
	r.mu.Lock()
	runs := make([]*Run, 0, len(r.live))
	for _, run := range r.live {
		runs = append(runs, run)
	}
	r.mu.Unlock()
	for _, run := range runs {
		if run.Current() == session {
			return strings.Join(append(Split(run.Deliver), Split(run.Promised)...), ",")
		}
	}
	return ""
}

// Live returns the profile's active runs in this process and every other process, oldest first.
func (r *Runner) Live(profile string) []Record {
	if profile == "" {
		return nil
	}
	r.mu.Lock()
	var own []*Run
	for _, run := range r.live {
		if run.Profile == profile {
			own = append(own, run)
		}
	}
	r.mu.Unlock()
	out := make([]Record, 0, len(own))
	for _, run := range own {
		out = append(out, r.Record(run))
	}
	others := r.elsewhere(profile)
	r.overlay(profile, others)
	out = append(out, others...)
	slices.SortFunc(out, func(a, b Record) int { return a.Started.Compare(b.Started) })
	return out
}
