package board

import (
	"database/sql"
	"encoding/json"
	"time"

	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
)

// Statuses of a task: the columns of the board in their order, then archived, which no column shows
const (
	Triage    = "triage"
	Todo      = "todo"
	Scheduled = "scheduled"
	Ready     = "ready"
	Running   = "running"
	Blocked   = "blocked"
	Review    = "review"
	Done      = "done"
	Archived  = "archived"
)

// Every status a task can have, the columns first in board order
var Statuses = []string{Triage, Todo, Scheduled, Ready, Running, Blocked, Review, Done, Archived}

// Kinds of workspace a task works in: a folder of its own the board removes once the task is done, a folder of this computer the task
// names, or a git worktree
const (
	Scratch  = "scratch"
	Dir      = "dir"
	Worktree = "worktree"
)

// Why a task is blocked: it waits on another task, on a person's answer, on something no agent can do, or on a failure that may pass
const (
	Dependency = "dependency"
	NeedsInput = "needs_input"
	Capability = "capability"
	Transient  = "transient"
)

// How a run ended, empty while it goes on
const (
	OutcomeCompleted   = "completed"
	OutcomeBlocked     = "blocked"
	OutcomeDependency  = "dependency_wait"
	OutcomeReview      = "review_requested"
	OutcomeChanges     = "changes_requested"
	OutcomeScheduled   = "scheduled"
	OutcomeCrashed     = "crashed"
	OutcomeTimedOut    = "timed_out"
	OutcomeStale       = "stale"
	OutcomeSpawnFailed = "spawn_failed"
	OutcomeRateLimited = "rate_limited"
	OutcomeGaveUp      = "gave_up"
	OutcomeReclaimed   = "reclaimed"
	OutcomeInterrupted = "interrupted"
)

// Outcomes a worker's own call ends its run with
var Handed = []string{OutcomeCompleted, OutcomeBlocked, OutcomeDependency, OutcomeReview, OutcomeChanges, OutcomeScheduled}

// Roles a task of a swarm plays, empty for any other task
const (
	RoleRoot        = "swarm_root"
	RoleWorker      = "swarm_worker"
	RoleVerifier    = "swarm_verifier"
	RoleSynthesizer = "swarm_synthesizer"
)

// Kinds of event a task records. The config package holds them, so screens pick from the same list.
const (
	EventCreated        = kanbanconfig.EventCreated
	EventBlocked        = kanbanconfig.EventBlocked
	EventDependency     = kanbanconfig.EventDependency
	EventPromoted       = kanbanconfig.EventPromoted
	EventClaimRejected  = kanbanconfig.EventClaimRejected
	EventClaimed        = kanbanconfig.EventClaimed
	EventReclaimed      = kanbanconfig.EventReclaimed
	EventCompleted      = kanbanconfig.EventCompleted
	EventPhantomCards   = kanbanconfig.EventPhantomCards
	EventEmptyResult    = kanbanconfig.EventEmptyResult
	EventGateRefused    = kanbanconfig.EventGateRefused
	EventPhantomRefs    = kanbanconfig.EventPhantomRefs
	EventBlockLoop      = kanbanconfig.EventBlockLoop
	EventReview         = kanbanconfig.EventReview
	EventChanges        = kanbanconfig.EventChanges
	EventPromotedManual = kanbanconfig.EventPromotedManual
	EventUnblocked      = kanbanconfig.EventUnblocked
	EventReviewReopened = kanbanconfig.EventReviewReopened
	EventStatus         = kanbanconfig.EventStatus
	EventInvalidated    = kanbanconfig.EventInvalidated
	EventSpecified      = kanbanconfig.EventSpecified
	EventDecomposed     = kanbanconfig.EventDecomposed
	EventLinked         = kanbanconfig.EventLinked
	EventUnlinked       = kanbanconfig.EventUnlinked
	EventAssigned       = kanbanconfig.EventAssigned
	EventModel          = kanbanconfig.EventModel
	EventRehomed        = kanbanconfig.EventRehomed
	EventReprioritized  = kanbanconfig.EventReprioritized
	EventEdited         = kanbanconfig.EventEdited
	EventCommented      = kanbanconfig.EventCommented
	EventAttached       = kanbanconfig.EventAttached
	EventDetached       = kanbanconfig.EventDetached
	EventScheduled      = kanbanconfig.EventScheduled
	EventWoke           = kanbanconfig.EventWoke
	EventArchived       = kanbanconfig.EventArchived
	EventCleanupShared  = kanbanconfig.EventCleanupShared
	EventScratchTip     = kanbanconfig.EventScratchTip
	EventHeartbeat      = kanbanconfig.EventHeartbeat
	EventSpawned        = kanbanconfig.EventSpawned
	EventSpawnFailed    = kanbanconfig.EventSpawnFailed
	EventCrashed        = kanbanconfig.EventCrashed
	EventViolation      = kanbanconfig.EventViolation
	EventTimedOut       = kanbanconfig.EventTimedOut
	EventStale          = kanbanconfig.EventStale
	EventRateLimited    = kanbanconfig.EventRateLimited
	EventGaveUp         = kanbanconfig.EventGaveUp
	EventInterrupted    = kanbanconfig.EventInterrupted
	EventResumed        = kanbanconfig.EventResumed
	EventRecovered      = kanbanconfig.EventRecovered
	EventReconciled     = kanbanconfig.EventReconciled
	EventNonspawnable   = kanbanconfig.EventNonspawnable
	EventGuarded        = kanbanconfig.EventGuarded
	EventAcceptance     = kanbanconfig.EventAcceptance
	EventImported       = kanbanconfig.EventImported
	EventGoal           = kanbanconfig.EventGoal
)

// Most bytes one attachment holds
const AttachmentLimit = 25 << 20

// Where a task works: the kind, the folder, and the branch of a worktree
type Workspace struct {
	Kind, Path, Branch string
}

// A task of a board as the store keeps it
type Task struct {
	ID, Title, Body string
	// Profile that runs it, empty for nobody
	Assignee string
	Status   string
	Priority int
	// Who made it: a profile, a person or the dispatcher
	CreatedBy                   string
	Created, Started, Completed time.Time
	Workspace                   Workspace
	// Claim of the attempt that runs it, empty while none does
	Claim  string
	Tenant string
	// Result the task was closed with, a line kept apart from the summaries of its runs
	Result string
	// Key that keeps a second create of the same work from making a second task
	Key string
	// Failed runs in a row, and the words of the last
	Failures    int
	LastFailure string
	// Longest one run may take, none when zero
	MaxRuntime time.Duration
	// Failures in a row after which it is blocked, the setting's when zero
	MaxRetries int
	// Last sign of progress of its worker
	Heartbeat time.Time
	// Run open now, zero for none
	Run    int64
	Skills []string
	// Model, provider and reasoning effort its worker is held to, the profile's own when empty
	Model, Provider, Effort string
	// Worked in a goal loop, with the most turns it takes, the default when zero
	Goal      bool
	GoalTurns int
	// Session it was made from, which its news wake, empty for none
	Session          string
	BlockKind        string
	BlockRecurrences int
	// local-only, OWNER/REPO, or the address of a GitHub pull request
	Contract string
	// When a scheduled task wakes on its own, zero for an unblock alone
	Until time.Time
	Role  string
	// Project the task is linked to, by its id, empty for none
	Project string
	// Writable lists the folders its worker changes without asking, besides the session's folder.
	Writable []string
}

// One attempt at a task
type Run struct {
	ID   int64
	Task string
	// Profile it ran as, and the column it was claimed from, ready or review
	Profile, Lane string
	Claim         string
	// Worker session, empty before its first turn
	Session string
	// Times it went on in a session an earlier attempt left, and goal turns taken
	Resumes, Turns int
	MaxRuntime     time.Duration
	Heartbeat      time.Time
	Started, Ended time.Time
	// How it ended, empty while it goes on
	Outcome, Summary, Error string
	Metadata                map[string]any
}

// Something that happened to a task
type Event struct {
	ID   int64
	Task string
	// Title and assignee of the task, filled by the reads that join them
	Title, Assignee string
	Run             int64
	Kind            string
	Payload         map[string]any
	At              time.Time
}

// Words a person or a worker left on a task
type Comment struct {
	ID           int64
	Task         string
	Author, Body string
	At           time.Time
	// Run of the worker that wrote it on its own task, zero for a person, a planner or a worker of another task
	Run int64
}

// A file kept with a task
type Attachment struct {
	ID                     int64
	Task, Name, Path, Type string
	Size                   int64
	By                     string
	At                     time.Time
}

// A chat or a session that hears what becomes of a task: where, who, how, and how far it heard
type Subscription struct {
	Task string
	// Chat app the chat is on, or session for a session of a window
	Place string
	// Chat on the app, or the id of the session
	Chat, Thread string
	// dm, group or channel
	Kind string
	// Person who asked, and the server or workspace the chat is part of
	Person, Scope string
	// Profile whose connection or session hears it
	Profile string
	// notify, notify+wake or wake
	Mode    string
	Created time.Time
	// Last event it was told of, and the last it was pinged for
	Seen, Pinged int64
	// Deliveries that failed in a row
	Failures int
}

// Places a subscription goes to besides the chat apps
const PlaceSession = "session"

// Ways a subscription hears of a task
const (
	ModeNotify = "notify"
	ModeBoth   = "notify+wake"
	ModeWake   = "wake"
)

// Columns of tasks in the order scanTask reads them
const taskColumns = "id, title, body, assignee, status, priority, created_by, created_at, started_at, completed_at, workspace_kind, " +
	"workspace_path, branch, claim, tenant, result, idempotency_key, failures, last_failure, max_runtime, max_retries, heartbeat_at, " +
	"current_run, skills, model, provider, effort, goal, goal_turns, session, block_kind, block_recurrences, contract, scheduled_until, " +
	"role, project, writable"

// Columns of runs in the order scanRun reads them
const runColumns = "id, task_id, profile, lane, claim, session, resumes, turns, max_runtime, heartbeat_at, started_at, ended_at, " +
	"outcome, summary, metadata, error"

// A row a read gives, of a query that returned one or of rows read in turn
type scanner interface{ Scan(dest ...any) error }

// Task of a row read with taskColumns
func scanTask(row scanner) (Task, error) {
	var t Task
	var created, runtime int64
	var started, completed, heartbeat, run, until sql.NullInt64
	var skills, writable string
	err := row.Scan(&t.ID, &t.Title, &t.Body, &t.Assignee, &t.Status, &t.Priority, &t.CreatedBy, &created, &started, &completed,
		&t.Workspace.Kind, &t.Workspace.Path, &t.Workspace.Branch, &t.Claim, &t.Tenant, &t.Result, &t.Key, &t.Failures, &t.LastFailure,
		&runtime, &t.MaxRetries, &heartbeat, &run, &skills, &t.Model, &t.Provider, &t.Effort, &t.Goal, &t.GoalTurns, &t.Session,
		&t.BlockKind, &t.BlockRecurrences, &t.Contract, &until, &t.Role, &t.Project, &writable)
	if err != nil {
		return Task{}, err
	}
	if json.Unmarshal([]byte(writable), &t.Writable) != nil {
		t.Writable = nil
	}
	t.Created, t.Started, t.Completed = time.Unix(created, 0), timeOf(started), timeOf(completed)
	t.MaxRuntime = time.Duration(runtime) * time.Second
	t.Heartbeat, t.Run, t.Until = timeOf(heartbeat), run.Int64, timeOf(until)
	// A list that does not read is no skills rather than a task that can't be shown
	if json.Unmarshal([]byte(skills), &t.Skills) != nil {
		t.Skills = nil
	}
	return t, nil
}

// Run of a row read with runColumns
func scanRun(row scanner) (Run, error) {
	var r Run
	var runtime, started int64
	var heartbeat, ended sql.NullInt64
	var metadata string
	err := row.Scan(&r.ID, &r.Task, &r.Profile, &r.Lane, &r.Claim, &r.Session, &r.Resumes, &r.Turns, &runtime, &heartbeat, &started, &ended,
		&r.Outcome, &r.Summary, &metadata, &r.Error)
	if err != nil {
		return Run{}, err
	}
	r.MaxRuntime = time.Duration(runtime) * time.Second
	r.Heartbeat, r.Started, r.Ended = timeOf(heartbeat), time.Unix(started, 0), timeOf(ended)
	r.Metadata = jsonMap(metadata)
	return r, nil
}

// Seconds of the time for a column, NULL for the zero time
func epoch(at time.Time) any {
	if at.IsZero() {
		return nil
	}
	return at.Unix()
}

// Time of a column of seconds, the zero time for NULL
func timeOf(seconds sql.NullInt64) time.Time {
	if !seconds.Valid {
		return time.Time{}
	}
	return time.Unix(seconds.Int64, 0)
}
