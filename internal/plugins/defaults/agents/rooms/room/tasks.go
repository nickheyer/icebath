package room

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// Room reply task limits and retention thresholds.
const (
	// MaxPromptBytes caps the byte length of a prompt sent to a member.
	MaxPromptBytes = 128 << 10
	// MaxInputEvents caps how many log events are passed to a member for one reply.
	MaxInputEvents = 128
	// maxResultBytes caps serialized task result size.
	maxResultBytes = 256 << 10
	// maxReason caps the character count of a deferral reason.
	maxReason = 1000
	// TaskRetention and TasksKept control pruning of completed tasks with already-logged outcomes.
	TaskRetention = 30 * 24 * time.Hour
	TasksKept     = 2048
	// pruneBatch caps tasks deleted per prune transaction.
	pruneBatch = 1000
)

// Task status values.
const (
	// Queued waits for execution in source sequence order.
	Queued = "queued"
	// Running is actively executing under a room lease.
	Running = "running"
	// Stopping has a pending stop request awaiting completion.
	Stopping = "stopping"
	// Indeterminate lost its running process and needs outcome reconciliation.
	Indeterminate = "indeterminate"
	// Deferred is paused until the user retries or cancels it.
	Deferred = "deferred"
	// Terminal task states.
	Settled   = "settled"
	Failed    = "failed"
	Cancelled = "cancelled"
)

// Ended reports whether status is a terminal task state.
func Ended(status string) bool {
	return status == Settled || status == Failed || status == Cancelled
}

// knownStatus reports whether status is one of the task states.
func knownStatus(status string) bool {
	switch status {
	case Queued, Running, Stopping, Indeterminate, Deferred, Settled, Failed, Cancelled:
		return true
	}
	return false
}

// Identity uniquely identifies a room task and its corresponding thread turn.
type Identity struct {
	Room   string
	Task   string
	Thread string
	Turn   string
}

// check validates all Identity fields.
func (i Identity) check() error {
	for _, field := range [][2]string{{i.Room, "room id"}, {i.Task, "task id"}, {i.Thread, "task thread"},
		{i.Turn, "turn id"}} {
		if err := exact(field[0], field[1]); err != nil {
			return err
		}
	}
	return nil
}

// Input records the deterministic log slice passed to a member for one reply.
type Input struct {
	// Watermark is the sequence number of the last event seen before this turn (0 if none).
	Watermark int64 `json:"watermark"`
	// Seqs lists input message sequence numbers in ascending log order after Watermark.
	Seqs []int64 `json:"seqs"`
}

// Work specifies the immutable inputs for a member reply or lead routing task.
type Work struct {
	// Member is the target member ID.
	Member string `json:"member"`
	// Discussion is the triggering user message event ID at Source sequence.
	Discussion string `json:"discussion"`
	Source     int64  `json:"source"`
	// Index is the zero-based position in Round, and Round is zero-based.
	Index  int    `json:"index"`
	Round  int    `json:"round"`
	Prompt string `json:"prompt"`
	Input  Input  `json:"input"`
	// Seen is the member's expected watermark after completing this turn.
	Seen int64 `json:"seen"`
	// Files lists bound attachments delivered to the member.
	Files []Bound `json:"files,omitempty"`
	// Routing marks a lead routing task at (Index=0, Round=0) reading up to Source-1 with no input events or files.
	Routing bool `json:"routing,omitempty"`
}

// check validates Work fields, input ordering, watermarks, files, and routing constraints.
func (w Work) check() error {
	if err := exact(w.Member, "member id"); err != nil {
		return err
	}
	if err := exact(w.Discussion, "discussion id"); err != nil {
		return err
	}
	switch {
	case strings.TrimSpace(w.Prompt) == "" || !utf8.ValidString(w.Prompt) || len(w.Prompt) > MaxPromptBytes:
		return refuse(causeInvalid, "Task prompt must be non-empty UTF-8 up to %d bytes.", MaxPromptBytes)
	case w.Source < 1 || w.Input.Watermark < 0:
		return refuse(causeInvalid, "Task requires a valid source message and read watermark.")
	case w.Index < 0 || w.Index >= MaxMembers || w.Round < 0:
		return refuse(causeInvalid, "Reply index and round must start at 0.")
	case w.Routing && (w.Index != 0 || w.Round != 0 || w.Seen < 1 || w.Seen != w.Source-1 || w.Input.Watermark != w.Seen ||
		len(w.Input.Seqs) > 0 || len(w.Files) > 0):
		return refuse(causeInvalid, "A routing task must be the lead's first reply read up to Source-1 with no inputs or files.")
	case !w.Routing && (len(w.Input.Seqs) < 1 || len(w.Input.Seqs) > MaxInputEvents):
		return refuse(causeInvalid, "A reply task requires between 1 and %d input messages.", MaxInputEvents)
	}
	last := w.Input.Watermark
	for _, seq := range w.Input.Seqs {
		if seq <= last {
			return refuse(causeInvalid, "Input messages must be strictly increasing after the member's watermark.")
		}
		last = seq
	}
	// Routing tasks read only up to Source-1 so the lead still receives its own routed message afterward.
	if w.Seen < last || w.Seen < w.Source && !w.Routing {
		return refuse(causeInvalid, "Seen position must cover the source message and all input messages.")
	}
	return checkBound(w.Files)
}

// Result stores the outcome or deferral metadata of a task.
type Result struct {
	// Message is the reply event ID and Text is its body.
	Message string `json:"message,omitempty"`
	Text    string `json:"text,omitempty"`
	// Error and Reason record failure or deferral details.
	Error  string `json:"error,omitempty"`
	Reason string `json:"reason,omitempty"`
	// Files lists attached reply files and To restricts recipients when non-empty.
	Files []File   `json:"files,omitempty"`
	To    []string `json:"to,omitempty"`
	// Truncated is set when reply text or error exceeded log size limits.
	Truncated bool `json:"truncated,omitempty"`
	// Retryable reports whether the user can retry this failed or deferred task.
	Retryable bool `json:"retryable,omitempty"`
	// Timeout is the execution limit in seconds when timed out.
	Timeout int64 `json:"timeout,omitempty"`
	// Tools lists the first tool calls of a settled reply for its turn.tools record, and Omitted counts the calls past them.
	Tools   []ToolUse `json:"tools,omitempty"`
	Omitted int       `json:"omitted,omitempty"`
}

// Task represents a persisted room reply task record.
type Task struct {
	Identity
	Work Work
	// Digest is the SHA-256 hex hash of canonical serialized Work.
	Digest string
	Status string
	// Generation counts start attempts, and Cancels counts stop requests.
	Generation int64
	Cancels    int64
	// RunAuthority, RunProcess, and RunLease identify the active execution lease (empty when not running).
	RunAuthority string
	RunProcess   string
	RunLease     int64
	// Cancel is the latest stop request ID.
	Cancel string
	// Settlement and Outcome record terminal completion metadata once settled.
	Settlement string
	Outcome    string
	// Result stores decoded completion or deferral metadata, if any.
	Result *Result
	// Lifecycle timestamps (zero when unset).
	Created, Updated, Started, Finished, Lost time.Time
	// kept holds raw JSON Result text for idempotent settlement checks.
	kept string
}

// Coordinates returns discussion coordinates matching this task's events.
func (t Task) Coordinates() Coordinates {
	return Coordinates{Discussion: t.Work.Discussion, Thread: t.Thread, Member: t.Work.Member, Index: t.Work.Index, Round: t.Work.Round,
		Task: t.Task, Turn: t.Turn}
}

// Attempt represents a single leased execution attempt of a task.
type Attempt struct {
	Identity
	Lease      Lease
	Generation int64
	Cancels    int64
}

// guard verifies that task still matches this active Attempt.
func (a Attempt) guard(task Task) error {
	if task.Status != Running || task.Generation != a.Generation || task.Cancels != a.Cancels || task.RunAuthority != a.Lease.Authority ||
		task.RunProcess != a.Lease.Process || task.RunLease != a.Lease.Generation {
		return ErrStaleTask
	}
	return nil
}

const (
	taskColumns = "room_id, id, thread_id, turn_id, source_seq, work, digest, status, generation, cancels, run_authority, run_process, " +
		"run_lease, cancel_id, settlement_id, settlement, result, created_at, updated_at, started_at, ended_at, lost_at"
	// taskOrder orders queued tasks by source message sequence, then creation order.
	taskOrder = "ORDER BY source_seq, created_at, id"
	// Common UPDATE column clauses for task transitions.
	settleSet = "status = ?, settlement_id = ?, settlement = ?, result = ?, ended_at = ?, updated_at = ?"
	cancelSet = "status = 'cancelled', cancels = ?, cancel_id = ?, ended_at = ?, updated_at = ?"
	// requeueSet resets task lease tracking when returning a task to queued state.
	requeueSet = "status = 'queued', run_authority = NULL, run_process = NULL, run_lease = NULL, started_at = NULL, updated_at = ?"
	// Optimistic concurrency predicates for task updates.
	tries    = "generation = ? AND cancels = ?"
	runFence = tries + " AND run_authority = ? AND run_process = ? AND run_lease = ?"
)

// encoded marshals w and returns its JSON string alongside its SHA-256 hex digest.
func (w Work) encoded() (string, string, error) {
	encoded, err := json.Marshal(w)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256(encoded)
	return string(encoded), hex.EncodeToString(sum[:]), nil
}

// scanTask scans a task row and verifies its work digest integrity.
func scanTask(row scanner) (Task, error) {
	var task Task
	var work string
	var source, created, updated int64
	var runAuthority, runProcess, cancel, settlementID, settlement, result sql.NullString
	var runLease, started, finished, lost sql.NullInt64
	if err := row.Scan(&task.Room, &task.Task, &task.Thread, &task.Turn, &source, &work, &task.Digest, &task.Status, &task.Generation,
		&task.Cancels, &runAuthority, &runProcess, &runLease, &cancel, &settlementID, &settlement, &result, &created, &updated, &started,
		&finished, &lost); err != nil {
		return Task{}, err
	}
	damaged := refuse(causeTaskTaken, "Stored task %s in room %s is corrupt and cannot be modified.", task.Task,
		task.Room)
	if err := json.Unmarshal([]byte(work), &task.Work); err != nil {
		return Task{}, damaged
	}
	encoded, digest, err := task.Work.encoded()
	if err != nil || encoded != work || digest != task.Digest || task.Work.Source != source {
		return Task{}, damaged
	}
	if result.Valid {
		var held Result
		if err := json.Unmarshal([]byte(result.String), &held); err != nil {
			return Task{}, err
		}
		task.Result, task.kept = &held, result.String
	}
	task.RunAuthority, task.RunProcess, task.RunLease = runAuthority.String, runProcess.String, runLease.Int64
	task.Cancel, task.Settlement, task.Outcome = cancel.String, settlementID.String, settlement.String
	task.Created, task.Updated = time.UnixMilli(created), time.UnixMilli(updated)
	task.Started, task.Finished, task.Lost = moment(started), moment(finished), moment(lost)
	return task, nil
}

// tasksOf queries and scans matching task rows in query order.
func tasksOf(ctx context.Context, q sqlitex.Querier, query string, args ...any) ([]Task, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Task
	for rows.Next() {
		task, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, task)
	}
	return out, rows.Err()
}

// taskOf fetches a task by Identity, verifying its thread and turn match.
func taskOf(ctx context.Context, q sqlitex.Querier, identity Identity) (Task, error) {
	task, err := scanTask(q.QueryRowContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE room_id = ? AND id = ?`, identity.Room,
		identity.Task))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return Task{}, ErrNoTask
	case err != nil:
		return Task{}, err
	case task.Identity != identity:
		return Task{}, refuse(causeTaskTaken, "Task %s belongs to a different thread or turn.", identity.Task)
	}
	return task, nil
}

// move describes a fenced task state transition.
type move struct {
	set     string
	sets    func(now int64) []any
	fence   string
	fenced  []any
	lease   *Lease
	binding *Binding
	done    func(task Task) (bool, error)
	guard   func(task Task) error
}

// move executes a single fenced task transition and snapshots updated state.
func (s *Store) move(ctx context.Context, identity Identity, m move) (Task, error) {
	if err := identity.check(); err != nil {
		return Task{}, err
	}
	var moved Task
	err := s.write(ctx, func(t *tx) error {
		moved = Task{}
		if m.binding != nil {
			if _, err := hosted(ctx, t, *m.binding); err != nil {
				return err
			}
		}
		task, err := taskOf(ctx, t, identity)
		if err != nil {
			return err
		}
		if m.done != nil {
			done, err := m.done(task)
			if err != nil {
				return err
			}
			if done {
				moved = task
				return nil
			}
		}
		if m.lease != nil {
			if err := t.holds(ctx, *m.lease); err != nil {
				return err
			}
		}
		if m.guard != nil {
			if err := m.guard(task); err != nil {
				return err
			}
		}
		args := append(append(m.sets(t.stamp()), identity.Room, identity.Task), m.fenced...)
		changed, err := one(t.ExecContext(ctx, `UPDATE tasks SET `+m.set+` WHERE room_id = ? AND id = ? AND `+m.fence, args...))
		if err != nil {
			return err
		}
		if !changed {
			return ErrStaleTask
		}
		if err := t.unask(ctx, identity.Room); err != nil {
			return err
		}
		if moved, err = taskOf(ctx, t, identity); err != nil {
			return err
		}
		return t.capture(ctx, identity.Room)
	})
	if err != nil {
		return Task{}, err
	}
	return moved, nil
}

// standing returns a guard checking expected status, generation, and cancel count.
func standing(status string, generation, cancels int64) func(task Task) error {
	return func(task Task) error {
		if task.Status != status || task.Generation != generation || task.Cancels != cancels {
			return ErrStaleTask
		}
		return nil
	}
}

// stopped returns an idempotency predicate checking status and cancel ID.
func stopped(status, cancel string) func(task Task) (bool, error) {
	return func(task Task) (bool, error) {
		return task.Status == status && task.Cancel == cancel, nil
	}
}

// settling validates settlement arguments and returns the serialized JSON plus idempotency checker.
func settling(id, outcome string, result Result) (string, func(task Task) (bool, error), error) {
	if err := exact(id, "settlement id"); err != nil {
		return "", nil, err
	}
	if outcome != Settled && outcome != Failed {
		return "", nil, refuse(causeInvalid, "Task outcome must be settled or failed.")
	}
	if err := checkFiles(result.Files); err != nil {
		return "", nil, err
	}
	for _, member := range result.To {
		if err := exact(member, "member id"); err != nil {
			return "", nil, err
		}
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return "", nil, err
	}
	if len(encoded) > maxResultBytes {
		return "", nil, refuse(causeInvalid, "Serialized task result exceeds the %d-byte limit.", maxResultBytes)
	}
	kept := string(encoded)
	return kept, func(task Task) (bool, error) {
		switch {
		case task.Settlement == "":
			return false, nil
		case task.Settlement == id && task.Outcome == outcome && task.kept == kept:
			return true, nil
		}
		return false, refuse(causeTaskTaken, "Task already completed with a different outcome.")
	}, nil
}

// deferring builds the JSON result and idempotency check for task deferral.
func deferring(reason string, generation, cancels int64) (string, func(task Task) (bool, error), error) {
	encoded, err := json.Marshal(Result{Reason: reason, Retryable: true})
	if err != nil {
		return "", nil, err
	}
	kept := string(encoded)
	return kept, func(task Task) (bool, error) {
		return task.Status == Deferred && task.Generation == generation && task.Cancels == cancels && task.kept == kept, nil
	}, nil
}

// counted validates non-negative cancel counts and 1-based attempt generations.
func counted(generation, cancels int64) error {
	if generation < 1 || cancels < 0 {
		return refuse(causeInvalid, "Task transitions require a 1-based attempt generation and non-negative cancel count.")
	}
	return nil
}

// Admit enqueues a reply task if the room log still ends at sequence after, returning existing tasks on identical retries.
func (s *Store) Admit(ctx context.Context, identity Identity, work Work, after int64) (Task, error) {
	if err := identity.check(); err != nil {
		return Task{}, err
	}
	if after < 0 {
		return Task{}, refuse(causeInvalid, "Log fence position cannot be negative.")
	}
	if err := work.check(); err != nil {
		return Task{}, err
	}
	encoded, digest, err := work.encoded()
	if err != nil {
		return Task{}, err
	}
	var admitted Task
	err = s.write(ctx, func(t *tx) error {
		admitted = Task{}
		found, err := wanted(ctx, t, identity.Room, false)
		if err != nil {
			return err
		}
		existing, err := taskOf(ctx, t, identity)
		switch {
		case err == nil && existing.Digest == digest:
			admitted = existing
			return nil
		case err == nil:
			return refuse(causeTaskTaken, "Task %s already exists with different work.", identity.Task)
		case !errors.Is(err, ErrNoTask):
			return err
		}
		if found.Latest != after {
			return ErrChanged
		}
		if err := found.seats(work.Member); err != nil {
			return err
		}
		var id, kind, thread string
		err = t.QueryRowContext(ctx, `SELECT id, kind, thread FROM events WHERE room_id = ? AND seq = ?`, identity.Room, work.Source).Scan(&id,
			&kind, &thread)
		switch {
		case err != nil && !errors.Is(err, sql.ErrNoRows):
			return err
		case err != nil || kind != KindMessage || id != work.Discussion || thread != identity.Thread || work.Seen > found.Latest:
			return refuse(causeInvalid, "Task source message and input events must belong to the target thread in the room log.")
		}
		var bound bool
		if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM tasks WHERE room_id = ? AND thread_id = ? AND turn_id = ?)`,
			identity.Room, identity.Thread, identity.Turn).Scan(&bound); err != nil {
			return err
		}
		if bound {
			return refuse(causeTaskTaken, "Turn %s is already assigned to another task.", identity.Turn)
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO tasks (room_id, id, thread_id, turn_id, source_seq, work, digest, status, generation, `+
			`cancels, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, 'queued', 0, 0, ?, ?)`, identity.Room, identity.Task, identity.Thread,
			identity.Turn, work.Source, encoded, digest, t.stamp(), t.stamp()); err != nil {
			return err
		}
		if admitted, err = taskOf(ctx, t, identity); err != nil {
			return err
		}
		return t.capture(ctx, identity.Room)
	})
	if err != nil {
		return Task{}, err
	}
	return admitted, nil
}

// Start transitions the head queued task to running under an active room lease when no task is active.
func (s *Store) Start(ctx context.Context, identity Identity, lease Lease, cancels int64) (Attempt, error) {
	if err := identity.check(); err != nil {
		return Attempt{}, err
	}
	if lease.Room != identity.Room || cancels < 0 {
		return Attempt{}, refuse(causeInvalid, "A task must start under a valid lease for its own room.")
	}
	var attempt Attempt
	err := s.write(ctx, func(t *tx) error {
		attempt = Attempt{}
		if err := t.holds(ctx, lease); err != nil {
			return err
		}
		task, err := taskOf(ctx, t, identity)
		switch {
		case err != nil:
			return err
		case task.Cancels != cancels:
			return ErrStaleTask
		case task.Status != Queued:
			return refuse(causeTransition, "Task cannot start in status %s.", task.Status)
		}
		var busy bool
		if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM tasks WHERE room_id = ? AND status IN ('running', 'stopping', `+
			`'indeterminate'))`, identity.Room).Scan(&busy); err != nil {
			return err
		}
		if busy {
			return refuse(causeTransition, "Cannot start next task while an earlier task is still active.")
		}
		var next string
		if err := t.QueryRowContext(ctx, `SELECT id FROM tasks WHERE room_id = ? AND status = 'queued' `+taskOrder+` LIMIT 1`,
			identity.Room).Scan(&next); err != nil {
			return err
		}
		if next != identity.Task {
			return refuse(causeTransition, "An earlier queued task in this room must start first.")
		}
		generation := task.Generation + 1
		changed, err := one(t.ExecContext(ctx, `UPDATE tasks SET status = 'running', generation = ?, run_authority = ?, run_process = ?, `+
			`run_lease = ?, started_at = ?, updated_at = ? WHERE room_id = ? AND id = ? AND status = 'queued' AND cancels = ?`, generation,
			lease.Authority, lease.Process, lease.Generation, t.stamp(), t.stamp(), identity.Room, identity.Task, cancels))
		if err != nil {
			return err
		}
		if !changed {
			return ErrStaleTask
		}
		attempt = Attempt{Identity: identity, Lease: lease, Generation: generation, Cancels: cancels}
		return t.capture(ctx, identity.Room)
	})
	if err != nil {
		return Attempt{}, err
	}
	return attempt, nil
}

// Settle completes a running attempt as settled or failed while holding the lease, returning prior state on idempotent replay.
func (s *Store) Settle(ctx context.Context, attempt Attempt, settlement, outcome string, result Result) (Task, error) {
	kept, done, err := settling(settlement, outcome, result)
	if err != nil {
		return Task{}, err
	}
	lease := attempt.Lease
	if lease.Room != attempt.Room {
		return Task{}, refuse(causeInvalid, "A task must settle under its own room lease.")
	}
	return s.move(ctx, attempt.Identity, move{set: settleSet,
		sets:  func(now int64) []any { return []any{outcome, settlement, outcome, kept, now, now} },
		fence: "status = 'running' AND " + runFence, fenced: []any{attempt.Generation, attempt.Cancels, lease.Authority, lease.Process,
			lease.Generation}, lease: &lease, done: done, guard: attempt.guard})
}

// SettleStopping completes a stopping task attempt when its result arrives before stop acknowledgment.
func (s *Store) SettleStopping(ctx context.Context, identity Identity, lease Lease, generation, cancels int64, settlement, outcome string,
	result Result) (Task, error) {
	kept, done, err := settling(settlement, outcome, result)
	if err != nil {
		return Task{}, err
	}
	if generation < 1 || cancels < 1 || lease.Room != identity.Room {
		return Task{}, refuse(causeInvalid, "Settling a stopping task requires a 1-based attempt, positive cancel count, and matching room lease.")
	}
	return s.move(ctx, identity, move{set: settleSet,
		sets:  func(now int64) []any { return []any{outcome, settlement, outcome, kept, now, now} },
		fence: "status = 'stopping' AND " + tries, fenced: []any{generation, cancels}, lease: &lease, done: done,
		guard: standing(Stopping, generation, cancels)})
}

// Resolve completes an indeterminate task using a recovered result under host authority binding.
func (s *Store) Resolve(ctx context.Context, identity Identity, binding Binding, generation, cancels int64, settlement, outcome string,
	result Result) (Task, error) {
	kept, done, err := settling(settlement, outcome, result)
	if err == nil {
		err = counted(generation, cancels)
	}
	if err != nil {
		return Task{}, err
	}
	return s.move(ctx, identity, move{set: settleSet,
		sets:  func(now int64) []any { return []any{outcome, settlement, outcome, kept, now, now} },
		fence: "status = 'indeterminate' AND " + tries, fenced: []any{generation, cancels}, binding: &binding, done: done,
		guard: standing(Indeterminate, generation, cancels)})
}

// ResolveCancel marks an indeterminate task cancelled once confirmed no longer running anywhere.
func (s *Store) ResolveCancel(ctx context.Context, identity Identity, binding Binding, generation, cancels int64,
	cancel string) (Task, error) {
	cancel, err := ident(cancel, "stop id")
	if err == nil {
		err = counted(generation, cancels)
	}
	if err != nil {
		return Task{}, err
	}
	return s.move(ctx, identity, move{set: cancelSet, sets: func(now int64) []any { return []any{cancels + 1, cancel, now, now} },
		fence: "status = 'indeterminate' AND " + tries, fenced: []any{generation, cancels}, binding: &binding, done: stopped(Cancelled, cancel),
		guard: standing(Indeterminate, generation, cancels)})
}

// Requeue returns an indeterminate task to queued status for retry at user request.
func (s *Store) Requeue(ctx context.Context, identity Identity, binding Binding, generation, cancels int64) (Task, error) {
	if err := counted(generation, cancels); err != nil {
		return Task{}, err
	}
	return s.move(ctx, identity, move{set: requeueSet + ", lost_at = NULL", sets: func(now int64) []any { return []any{now} },
		fence: "status = 'indeterminate' AND " + tries, fenced: []any{generation, cancels}, binding: &binding,
		guard: standing(Indeterminate, generation, cancels)})
}

// Adopt resumes tracking an indeterminate remote-member task still running elsewhere under the current room lease.
func (s *Store) Adopt(ctx context.Context, identity Identity, lease Lease, generation, cancels int64) (Attempt, error) {
	if err := counted(generation, cancels); err != nil {
		return Attempt{}, err
	}
	if lease.Room != identity.Room || generation < 1 {
		return Attempt{}, refuse(causeInvalid, "An indeterminate task must be adopted under its own room lease.")
	}
	_, err := s.move(ctx, identity, move{set: "status = 'running', run_authority = ?, run_process = ?, run_lease = ?, lost_at = NULL, " +
		"updated_at = ?", sets: func(now int64) []any { return []any{lease.Authority, lease.Process, lease.Generation, now} },
		fence: "status = 'indeterminate' AND " + tries, fenced: []any{generation, cancels}, lease: &lease,
		guard: standing(Indeterminate, generation, cancels)})
	if err != nil {
		return Attempt{}, err
	}
	return Attempt{Identity: identity, Lease: lease, Generation: generation, Cancels: cancels}, nil
}

// Defer marks an indeterminate task deferred under lease with reason so later tasks proceed until user retry.
func (s *Store) Defer(ctx context.Context, identity Identity, lease Lease, generation, cancels int64, reason string) (Task, error) {
	if err := exact(reason, "wait reason"); err != nil {
		return Task{}, err
	}
	if err := counted(generation, cancels); err != nil {
		return Task{}, err
	}
	if lease.Room != identity.Room {
		return Task{}, refuse(causeInvalid, "A task must be deferred under its own room lease.")
	}
	kept, done, err := deferring(reason, generation, cancels)
	if err != nil {
		return Task{}, err
	}
	return s.move(ctx, identity, move{set: "status = 'deferred', result = ?, ended_at = ?, updated_at = ?",
		sets:  func(now int64) []any { return []any{kept, now, now} },
		fence: "status = 'indeterminate' AND " + tries, fenced: []any{generation, cancels}, lease: &lease, done: done,
		guard: standing(Indeterminate, generation, cancels)})
}

// RequeueDeferred returns a deferred task to the queue for user-initiated retry.
func (s *Store) RequeueDeferred(ctx context.Context, identity Identity, binding Binding, generation, cancels int64) (Task, error) {
	if err := counted(generation, cancels); err != nil {
		return Task{}, err
	}
	return s.move(ctx, identity, move{set: requeueSet + ", result = NULL, ended_at = NULL, lost_at = NULL",
		sets:  func(now int64) []any { return []any{now} },
		fence: "status = 'deferred' AND " + tries, fenced: []any{generation, cancels}, binding: &binding,
		guard: standing(Deferred, generation, cancels)})
}

// RequeueRunning returns a running attempt to queued status if shut down before execution began.
func (s *Store) RequeueRunning(ctx context.Context, attempt Attempt) (Task, error) {
	lease := attempt.Lease
	if lease.Room != attempt.Room {
		return Task{}, refuse(causeInvalid, "A task must be requeued under its own room lease.")
	}
	return s.move(ctx, attempt.Identity, move{set: requeueSet, sets: func(now int64) []any { return []any{now} },
		fence: "status = 'running' AND " + runFence, fenced: []any{attempt.Generation, attempt.Cancels, lease.Authority, lease.Process,
			lease.Generation}, lease: &lease, guard: attempt.guard, done: func(task Task) (bool, error) {
			return task.Status == Queued && task.Generation == attempt.Generation && task.Cancels == attempt.Cancels &&
				task.RunAuthority == "" && task.RunProcess == "" && task.RunLease == 0, nil
		}})
}

// DeferRunning transitions a running attempt to deferred status with reason when it could not be delivered.
func (s *Store) DeferRunning(ctx context.Context, attempt Attempt, reason string) (Task, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" || utf8.RuneCountInString(reason) > maxReason {
		return Task{}, refuse(causeInvalid, "Wait reason must be non-empty and at most %d characters.", maxReason)
	}
	lease := attempt.Lease
	if lease.Room != attempt.Room {
		return Task{}, refuse(causeInvalid, "A task must be deferred under its own room lease.")
	}
	kept, done, err := deferring(reason, attempt.Generation, attempt.Cancels)
	if err != nil {
		return Task{}, err
	}
	return s.move(ctx, attempt.Identity, move{set: "status = 'deferred', result = ?, ended_at = ?, updated_at = ?",
		sets:  func(now int64) []any { return []any{kept, now, now} },
		fence: "status = 'running' AND " + runFence, fenced: []any{attempt.Generation, attempt.Cancels, lease.Authority, lease.Process,
			lease.Generation}, lease: &lease, done: done, guard: attempt.guard})
}

// DeferStopping defers a stopping task when the remote stop cannot be confirmed, unblocking subsequent tasks without cancelling execution.
func (s *Store) DeferStopping(ctx context.Context, identity Identity, lease Lease, generation, cancels int64, reason string) (Task,
	error) {
	if err := exact(reason, "wait reason"); err != nil {
		return Task{}, err
	}
	if err := counted(generation, cancels); err != nil {
		return Task{}, err
	}
	if lease.Room != identity.Room {
		return Task{}, refuse(causeInvalid, "A task must be deferred under its own room lease.")
	}
	kept, done, err := deferring(reason, generation, cancels)
	if err != nil {
		return Task{}, err
	}
	return s.move(ctx, identity, move{set: "status = 'deferred', result = ?, ended_at = ?, updated_at = ?",
		sets:  func(now int64) []any { return []any{kept, now, now} },
		fence: "status = 'stopping' AND " + tries, fenced: []any{generation, cancels}, lease: &lease, done: done,
		guard: standing(Stopping, generation, cancels)})
}

// Cancel transitions a queued or deferred task directly to cancelled under stop request ID cancel.
func (s *Store) Cancel(ctx context.Context, identity Identity, cancel string, cancels int64) (Task, error) {
	cancel, err := ident(cancel, "stop id")
	if err != nil {
		return Task{}, err
	}
	if cancels < 0 {
		return Task{}, refuse(causeInvalid, "Task cancel count cannot be negative.")
	}
	return s.move(ctx, identity, move{set: cancelSet, sets: func(now int64) []any { return []any{cancels + 1, cancel, now, now} },
		fence: "status IN ('queued', 'deferred') AND cancels = ?", fenced: []any{cancels}, done: stopped(Cancelled, cancel),
		guard: func(task Task) error {
			switch {
			case Ended(task.Status):
				return refuse(causeTransition, "Task is already %s and cannot be cancelled.", task.Status)
			case task.Status != Queued && task.Status != Deferred:
				return refuse(causeTransition, "Running tasks must be stopped before cancelling.")
			case task.Cancels != cancels:
				return ErrStaleTask
			}
			return nil
		}})
}

// BeginStop marks a running or indeterminate task as stopping under cancel without yet cancelling it.
func (s *Store) BeginStop(ctx context.Context, identity Identity, cancel string, cancels int64) (Task, error) {
	cancel, err := ident(cancel, "stop id")
	if err != nil {
		return Task{}, err
	}
	if cancels < 0 {
		return Task{}, refuse(causeInvalid, "Task cancel count cannot be negative.")
	}
	return s.move(ctx, identity, move{set: "status = 'stopping', cancels = ?, cancel_id = ?, updated_at = ?",
		sets:  func(now int64) []any { return []any{cancels + 1, cancel, now} },
		fence: "status IN ('running', 'indeterminate') AND cancels = ?", fenced: []any{cancels}, done: stopped(Stopping, cancel),
		guard: func(task Task) error {
			switch {
			case Ended(task.Status) || task.Status == Queued:
				return refuse(causeTransition, "Task in status %s does not require stopping.", task.Status)
			case task.Cancels != cancels:
				return ErrStaleTask
			}
			return nil
		}})
}

// CompleteStop marks a stopping task cancelled once its runner confirms cancellation under cancel.
func (s *Store) CompleteStop(ctx context.Context, identity Identity, cancel string, cancels int64) (Task, error) {
	cancel, err := ident(cancel, "stop id")
	if err != nil {
		return Task{}, err
	}
	return s.move(ctx, identity, move{set: "status = 'cancelled', ended_at = ?, updated_at = ?",
		sets:  func(now int64) []any { return []any{now, now} },
		fence: "status = 'stopping' AND cancel_id = ? AND cancels = ?", fenced: []any{cancel, cancels}, done: stopped(Cancelled, cancel),
		guard: func(task Task) error {
			if task.Status != Stopping || task.Cancel != cancel || task.Cancels != cancels {
				return ErrStaleTask
			}
			return nil
		}})
}

// Recover transitions running tasks not owned by lease to indeterminate and returns queued and indeterminate tasks in execution order.
func (s *Store) Recover(ctx context.Context, lease Lease) (queued, lost []Identity, err error) {
	err = s.write(ctx, func(t *tx) error {
		queued, lost = nil, nil
		if err := t.holds(ctx, lease); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE tasks SET status = 'indeterminate', lost_at = ?, updated_at = ? WHERE room_id = ? AND `+
			`status = 'running' AND NOT (run_authority = ? AND run_process = ? AND run_lease = ?)`, t.stamp(), t.stamp(), lease.Room,
			lease.Authority, lease.Process, lease.Generation); err != nil {
			return err
		}
		if err := t.unask(ctx, lease.Room); err != nil {
			return err
		}
		found, err := tasksOf(ctx, t, `SELECT `+taskColumns+` FROM tasks WHERE room_id = ? AND status IN ('queued', 'indeterminate') `+
			taskOrder, lease.Room)
		if err != nil {
			return err
		}
		for _, task := range found {
			if task.Status == Queued {
				queued = append(queued, task.Identity)
			} else {
				lost = append(lost, task.Identity)
			}
		}
		return t.capture(ctx, lease.Room)
	})
	if err != nil {
		return nil, nil, err
	}
	return queued, lost, nil
}

// Task loads a single task matching identity.
func (s *Store) Task(ctx context.Context, identity Identity) (Task, error) {
	if err := identity.check(); err != nil {
		return Task{}, err
	}
	var task Task
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		task, err = taskOf(ctx, q, identity)
		return err
	})
	return task, err
}

// TaskOfTurn returns the task assigned to identity's thread and turn, or false if none exists.
func (s *Store) TaskOfTurn(ctx context.Context, identity Identity) (Task, bool, error) {
	var task Task
	var found bool
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		task, err = scanTask(q.QueryRowContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE room_id = ? AND thread_id = ? AND turn_id = ?`,
			identity.Room, identity.Thread, identity.Turn))
		if errors.Is(err, sql.ErrNoRows) {
			task, found = Task{}, false
			return nil
		}
		found = err == nil
		return err
	})
	return task, found, err
}

// Tasks returns room tasks in execution order, optionally filtered by status values.
func (s *Store) Tasks(ctx context.Context, room string, standings ...string) ([]Task, error) {
	room, err := ident(room, "room id")
	if err != nil {
		return nil, err
	}
	args := []any{room}
	for _, status := range standings {
		if !knownStatus(status) {
			return nil, refuse(causeInvalid, "Unknown task status %s.", status)
		}
		args = append(args, status)
	}
	query := `SELECT ` + taskColumns + ` FROM tasks WHERE room_id = ? `
	if len(standings) > 0 {
		query += `AND status IN (` + marks(len(standings)) + `) `
	}
	var out []Task
	err = s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		out, err = tasksOf(ctx, q, query+taskOrder, args...)
		return err
	})
	return out, err
}

// Counts returns non-zero task counts grouped by status for room.
func (s *Store) Counts(ctx context.Context, room string) (map[string]int, error) {
	room, err := ident(room, "room id")
	if err != nil {
		return nil, err
	}
	var out map[string]int
	err = s.read(ctx, func(q sqlitex.Querier) error {
		out = map[string]int{}
		rows, err := q.QueryContext(ctx, `SELECT status, COUNT(*) FROM tasks WHERE room_id = ? GROUP BY status`, room)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var status string
			var count int
			if err := rows.Scan(&status, &count); err != nil {
				return err
			}
			out[status] = count
		}
		return rows.Err()
	})
	return out, err
}

// Standing summarizes active work, pending approvals, stalls, and lease status for a room.
type Standing struct {
	// Counts tracks non-terminal task counts by status.
	Counts map[string]int
	// Asks counts unanswered approval requests.
	Asks int
	// Stalled indicates repeated preparation failures halted automatic execution.
	Stalled bool
	// Held indicates whether an active lease is currently held.
	Held bool
}

// Standings returns room work summaries keyed by room ID, omitting idle rooms.
func (s *Store) Standings(ctx context.Context) (map[string]Standing, error) {
	var out map[string]Standing
	err := s.read(ctx, func(q sqlitex.Querier) error {
		out = map[string]Standing{}
		each := func(query string, note func(standing *Standing, word string, count int), args ...any) error {
			rows, err := q.QueryContext(ctx, query, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var room, word string
				var count int
				if err := rows.Scan(&room, &word, &count); err != nil {
					return err
				}
				standing := out[room]
				if standing.Counts == nil {
					standing.Counts = map[string]int{}
				}
				note(&standing, word, count)
				out[room] = standing
			}
			return rows.Err()
		}
		if err := each(`SELECT room_id, status, COUNT(*) FROM tasks WHERE status IN ('queued', 'running', 'stopping', 'indeterminate', `+
			`'deferred') GROUP BY room_id, status`, func(standing *Standing, status string, count int) {
			standing.Counts[status] = count
		}); err != nil {
			return err
		}
		if err := each(`SELECT room_id, '', COUNT(*) FROM asks WHERE choice = '' GROUP BY room_id`,
			func(standing *Standing, _ string, count int) { standing.Asks = count }); err != nil {
			return err
		}
		if err := each(`SELECT room_id, '', 1 FROM stalls WHERE stalled = 1`,
			func(standing *Standing, _ string, _ int) { standing.Stalled = true }); err != nil {
			return err
		}
		return each(`SELECT room_id, '', 1 FROM leases WHERE released_at IS NULL AND expires_at > ?`,
			func(standing *Standing, _ string, _ int) { standing.Held = true }, time.Now().UnixMilli())
	})
	return out, err
}

// PruneTasks deletes completed, logged tasks beyond TasksKept or older than TaskRetention, returning the count removed.
func (s *Store) PruneTasks(ctx context.Context, room string) (int, error) {
	room, err := ident(room, "room id")
	if err != nil {
		return 0, err
	}
	var gone int
	err = s.write(ctx, func(t *tx) error {
		gone = 0
		rows, err := t.QueryContext(ctx, `SELECT t.id, t.ended_at FROM tasks t WHERE t.room_id = ? AND t.status IN ('settled', 'failed', `+
			`'cancelled') AND EXISTS (SELECT 1 FROM publications p WHERE p.room_id = t.room_id AND p.task_id = t.id AND p.kind IN `+
			`('turn.settled', 'turn.failed', 'turn.cancelled')) ORDER BY t.ended_at DESC, t.id`, room)
		if err != nil {
			return err
		}
		cutoff := t.now.Add(-TaskRetention).UnixMilli()
		picked := []any{room}
		for index := 0; rows.Next() && len(picked) <= pruneBatch; index++ {
			var id string
			var ended sql.NullInt64
			if err := rows.Scan(&id, &ended); err != nil {
				rows.Close()
				return err
			}
			if index >= TasksKept || ended.Valid && ended.Int64 <= cutoff {
				picked = append(picked, id)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if len(picked) == 1 {
			return nil
		}
		result, err := t.ExecContext(ctx, `DELETE FROM tasks WHERE room_id = ? AND id IN (`+marks(len(picked)-1)+`)`, picked...)
		if err != nil {
			return err
		}
		removed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		gone = int(removed)
		// Delete publication receipts for pruned tasks since they are no longer needed.
		_, err = t.ExecContext(ctx, `DELETE FROM receipts WHERE room_id = ? AND task_id IN (`+marks(len(picked)-1)+`)`, picked...)
		return err
	})
	return gone, err
}
