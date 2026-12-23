package board

import (
	"database/sql"
	"encoding/json"
	"time"

	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Task lifecycle statuses. The first eight are the board columns.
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

// Statuses lists all valid task statuses in board order.
var Statuses = []string{Triage, Todo, Scheduled, Ready, Running, Blocked, Review, Done, Archived}

// Task workspace kinds.
const (
	Scratch  = "scratch"
	Dir      = "dir"
	Worktree = "worktree"
)

// Valid block reasons for blocked tasks.
const (
	Dependency = "dependency"
	NeedsInput = "needs_input"
	Capability = "capability"
	Transient  = "transient"
)

// Task run terminal outcome values.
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

// Handed: lists run outcomes triggered explicitly by worker tool calls.
var Handed = []string{OutcomeCompleted, OutcomeBlocked, OutcomeDependency, OutcomeReview, OutcomeChanges, OutcomeScheduled}

// Swarm task role identifiers.
const (
	RoleRoot        = "swarm_root"
	RoleWorker      = "swarm_worker"
	RoleVerifier    = "swarm_verifier"
	RoleSynthesizer = "swarm_synthesizer"
)

// Task event kinds re-exported from kanban/config.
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
	EventDeleted        = kanbanconfig.EventDeleted
)

// AttachmentLimit is the maximum allowed attachment size in bytes (25 MiB).
const AttachmentLimit = 25 << 20

// Workspace specifies where a task executes.
type Workspace struct {
	Kind, Path, Branch string
}

// Task represents a kanban task record.
type Task struct {
	ID, Title, Body string
	// Assigned profile name, or empty if unassigned.
	Assignee string
	Status   string
	Priority int
	// Creator identifier (profile, user, or dispatcher).
	CreatedBy                   string
	Created, Started, Completed time.Time
	Workspace                   Workspace
	// Active attempt lock claim, or empty.
	Claim  string
	Tenant string
	// Final task completion result string.
	Result string
	// Idempotency key preventing duplicate task creation.
	Key string
	// Consecutive failure count and most recent error message.
	Failures    int
	LastFailure string
	// Maximum runtime per run, where zero disables the limit.
	MaxRuntime time.Duration
	// Consecutive failure limit before blocking, where zero uses the global setting.
	MaxRetries int
	// Timestamp of the latest worker heartbeat.
	Heartbeat time.Time
	// Active run ID, or 0 if inactive.
	Run    int64
	Skills []string
	// Per-task model, provider, and reasoning effort overrides.
	Model, Provider, Effort string
	// Whether the task runs in a goal loop and optional max turn limit.
	Goal      bool
	GoalTurns int
	// Originating session ID for notifications, or empty.
	Session          string
	BlockKind        string
	BlockRecurrences int
	// Completion contract: local-only, OWNER/REPO, or PR URL.
	Contract string
	// Scheduled wake timestamp, where zero requires a manual unblock.
	Until time.Time
	Role  string
	// Linked project ID, or empty.
	Project string
	// Extra writable folders granted to the task worker.
	Writable []string
	// Chat sender attributed to the task text (creator, latest title/body editor, or first commenter on an unattributed task).
	// Zero when created and edited only by a local user, client, or icebath.
	By tools.Author
	// Guard reason blocking By from relaxing protections (tools.GuardOf), or empty. Guarded tasks do not receive extra writable folders.
	Guard string
}

// Run represents a single execution attempt for a task.
type Run struct {
	ID   int64
	Task string
	// Profile name and source column (ready or review).
	Profile, Lane string
	Claim         string
	// Worker session ID, populated once started.
	Session string
	// Session resume count and completed goal turns.
	Resumes, Turns int
	MaxRuntime     time.Duration
	// Lease of a hand-claimed run, renewed by each heartbeat, and when it runs out, both zero for runs icebath started.
	Lease          time.Duration
	Expires        time.Time
	Heartbeat      time.Time
	Started, Ended time.Time
	// Final outcome, summary, and error, empty while running.
	Outcome, Summary, Error string
	Metadata                map[string]any
}

// Event represents an entry in a task's audit log.
type Event struct {
	ID   int64
	Task string
	// Task title and assignee populated by joined queries.
	Title, Assignee string
	Run             int64
	Kind            string
	Payload         map[string]any
	At              time.Time
}

// Comment represents a note posted on a task.
type Comment struct {
	ID           int64
	Task         string
	Author, Body string
	At           time.Time
	// Originating run ID when posted by the task's active worker, otherwise zero.
	Run int64
}

// Attachment represents a file attached to a task.
type Attachment struct {
	ID                     int64
	Task, Name, Path, Type string
	Size                   int64
	By                     string
	At                     time.Time
}

// Subscription tracks a chat or session subscribed to task lifecycle events.
type Subscription struct {
	Task string
	// Destination channel type (chat app name or PlaceSession).
	Place string
	// Chat identifier or session ID.
	Chat, Thread string
	// Chat kind (dm, group, or channel).
	Kind string
	// Subscriber user and optional server/workspace scope.
	Person, Scope string
	// Profile owning the notification channel or session.
	Profile string
	// Delivery mode: notify, notify+wake, or wake.
	Mode    string
	Created time.Time
	// Cursor IDs of the last delivered and last pinged events.
	Seen, Pinged int64
	// Consecutive delivery failure count.
	Failures int
	// Chat sender who created the subscription (zero when local or from a client). Triggered wakes run under this author.
	By tools.Author
}

// PlaceSession identifies subscriptions that deliver to a session.
const PlaceSession = "session"

// Valid subscription delivery modes.
const (
	ModeNotify = "notify"
	ModeBoth   = "notify+wake"
	ModeWake   = "wake"
)

// SQL columns matching scanTask field order.
const taskColumns = "id, title, body, assignee, status, priority, created_by, created_at, started_at, completed_at, workspace_kind, " +
	"workspace_path, branch, claim, tenant, result, idempotency_key, failures, last_failure, max_runtime, max_retries, heartbeat_at, " +
	"current_run, skills, model, provider, effort, goal, goal_turns, session, block_kind, block_recurrences, contract, scheduled_until, " +
	"role, project, writable, author, guard"

// SQL columns matching scanRun field order.
const runColumns = "id, task_id, profile, lane, claim, session, resumes, turns, max_runtime, lease, expires, heartbeat_at, started_at, " +
	"ended_at, outcome, summary, metadata, error"

// scanner abstracts *sql.Row and *sql.Rows for row scanning helpers.
type scanner interface{ Scan(dest ...any) error }

// scanTask scans a row selected with taskColumns into a Task.
func scanTask(row scanner) (Task, error) {
	var t Task
	var created, runtime int64
	var started, completed, heartbeat, run, until sql.NullInt64
	var skills, writable, author string
	err := row.Scan(&t.ID, &t.Title, &t.Body, &t.Assignee, &t.Status, &t.Priority, &t.CreatedBy, &created, &started, &completed,
		&t.Workspace.Kind, &t.Workspace.Path, &t.Workspace.Branch, &t.Claim, &t.Tenant, &t.Result, &t.Key, &t.Failures, &t.LastFailure,
		&runtime, &t.MaxRetries, &heartbeat, &run, &skills, &t.Model, &t.Provider, &t.Effort, &t.Goal, &t.GoalTurns, &t.Session,
		&t.BlockKind, &t.BlockRecurrences, &t.Contract, &until, &t.Role, &t.Project, &writable, &author, &t.Guard)
	if err != nil {
		return Task{}, err
	}
	t.By = authorOf(author)
	if json.Unmarshal([]byte(writable), &t.Writable) != nil {
		t.Writable = nil
	}
	t.Created, t.Started, t.Completed = time.Unix(created, 0), timeOf(started), timeOf(completed)
	t.MaxRuntime = time.Duration(runtime) * time.Second
	t.Heartbeat, t.Run, t.Until = timeOf(heartbeat), run.Int64, timeOf(until)
	// Ignore malformed skills JSON so the task remains readable.
	if json.Unmarshal([]byte(skills), &t.Skills) != nil {
		t.Skills = nil
	}
	return t, nil
}

// scanRun scans a row selected with runColumns into a Run.
func scanRun(row scanner) (Run, error) {
	var r Run
	var runtime, lease, started int64
	var expires, heartbeat, ended sql.NullInt64
	var metadata string
	err := row.Scan(&r.ID, &r.Task, &r.Profile, &r.Lane, &r.Claim, &r.Session, &r.Resumes, &r.Turns, &runtime, &lease, &expires, &heartbeat,
		&started, &ended, &r.Outcome, &r.Summary, &metadata, &r.Error)
	if err != nil {
		return Run{}, err
	}
	r.MaxRuntime, r.Lease, r.Expires = time.Duration(runtime)*time.Second, time.Duration(lease)*time.Second, timeOf(expires)
	r.Heartbeat, r.Started, r.Ended = timeOf(heartbeat), time.Unix(started, 0), timeOf(ended)
	r.Metadata = jsonMap(metadata)
	return r, nil
}

// authorText serializes a chat sender to JSON for storage in an author column, or returns "" for local users.
func authorText(by tools.Author) string {
	if by == (tools.Author{}) {
		return ""
	}
	return jsonText(by)
}

// authorOf parses a stored author column into a cleaned Author, returning the zero value (local user) if empty or invalid.
func authorOf(text string) tools.Author {
	var by tools.Author
	if text == "" || json.Unmarshal([]byte(text), &by) != nil {
		return tools.Author{}
	}
	cleaned, _ := tools.CleanAuthor(by.ID, by.Name, by.Bot, by.Hops, "")
	return cleaned
}

// epoch converts a non-zero time.Time to Unix seconds, or nil for SQL NULL.
func epoch(at time.Time) any {
	if at.IsZero() {
		return nil
	}
	return at.Unix()
}

// timeOf converts nullable Unix seconds into time.Time.
func timeOf(seconds sql.NullInt64) time.Time {
	if !seconds.Valid {
		return time.Time{}
	}
	return time.Unix(seconds.Int64, 0)
}
