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

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// What the store keeps of the replies members owe at most
const (
	// Most bytes of what a member is sent for one reply
	MaxPromptBytes = 128 << 10
	// Most events of the log a member is handed at once for one reply
	MaxInputEvents = 128
	// Most bytes of what is kept of how a reply ended
	maxResultBytes = 256 << 10
	// Most characters of why a running reply is put off
	maxReason = 1000
	// How long a task that ended is kept once its outcome is in the log, and how many of them a room keeps whatever their age
	TaskRetention = 30 * 24 * time.Hour
	TasksKept     = 2048
	// Most tasks one prune removes
	pruneBatch = 1000
)

// How a task stands
const (
	// Waits its turn, the first by the message it answers going first
	Queued = "queued"
	// A member works on it under the lease of the room
	Running = "running"
	// A stop was asked while it ran and is not acknowledged yet
	Stopping = "stopping"
	// The icebath that ran it went away, and nobody knows yet how it ended
	Indeterminate = "indeterminate"
	// Put off until the user has it tried again or lets it go
	Deferred = "deferred"
	// Ended: with a reply or a pass, with a failure, or stopped
	Settled   = "settled"
	Failed    = "failed"
	Cancelled = "cancelled"
)

// Whether a task of the standing is over for good
func Ended(status string) bool {
	return status == Settled || status == Failed || status == Cancelled
}

var statuses = map[string]bool{Queued: true, Running: true, Stopping: true, Indeterminate: true, Deferred: true, Settled: true,
	Failed: true, Cancelled: true}

// What names one reply a member owes: its room, the task that runs it, and the turn in its thread it is
type Identity struct {
	Room   string
	Task   string
	Thread string
	Turn   string
}

// Refusal of an identity whose ids are not well formed
func (i Identity) check() error {
	for _, field := range [][2]string{{i.Room, "room id"}, {i.Task, "task id"}, {i.Thread, "task thread"},
		{i.Turn, "turn id"}} {
		if err := exact(field[0], field[1]); err != nil {
			return err
		}
	}
	return nil
}

// Events of the log a member is handed for one reply, fixed as the task is made so the reply can be told again as it was
type Input struct {
	// Seq of the newest event the member had read before, 0 for none
	Watermark int64 `json:"watermark"`
	// Seqs of the messages it is handed, oldest first, each after the watermark
	Seqs []int64 `json:"seqs"`
}

// What a member is sent for one reply, and where the reply stands in its discussion. The profile it answers as is the one its seat in
// the room names when the reply starts
type Work struct {
	// Member that answers
	Member string `json:"member"`
	// Id of the event of the message of the user the discussion answers, and its seq
	Discussion string `json:"discussion"`
	Source     int64  `json:"source"`
	// Place of the member among those that answer in its round and the round, both from 0
	Index  int    `json:"index"`
	Round  int    `json:"round"`
	Prompt string `json:"prompt"`
	Input  Input  `json:"input"`
	// Seq of the newest event the member has read once it answered
	Seen int64 `json:"seen"`
	// Files of the messages it is handed
	Files []Bound `json:"files,omitempty"`
	// The task is the routing task of the lead of the room, which picks who takes a message that names nobody: its reply at the first place
	// of the first round, read through the event before the message and handed nothing but the message
	Routing bool `json:"routing,omitempty"`
}

// Refusal of work that is not what a task may carry: who answers what, a prompt within its size, the messages handed in the order of the
// log, files as a task hands them, and a routing task the way the plan makes it
func (w Work) check() error {
	if err := exact(w.Member, "member id"); err != nil {
		return err
	}
	if err := exact(w.Discussion, "discussion id"); err != nil {
		return err
	}
	switch {
	case strings.TrimSpace(w.Prompt) == "" || !utf8.ValidString(w.Prompt) || len(w.Prompt) > MaxPromptBytes:
		return refuse(causeInvalid, "A member is sent text of up to %d bytes for a reply.", MaxPromptBytes)
	case w.Source < 1 || w.Input.Watermark < 0:
		return refuse(causeInvalid, "A task needs its target message and its member's last read event.")
	case w.Index < 0 || w.Index >= MaxMembers || w.Round < 0:
		return refuse(causeInvalid, "A reply has a place in its round and a round, both counted from 0.")
	case w.Routing && (w.Index != 0 || w.Round != 0 || w.Seen < 1 || w.Seen != w.Source-1 || w.Input.Watermark != w.Seen ||
		len(w.Input.Seqs) > 0 || len(w.Files) > 0):
		return refuse(causeInvalid, "A routing task is the lead's first reply to a message, read through the event before it and handed "+
			"nothing.")
	case !w.Routing && (len(w.Input.Seqs) < 1 || len(w.Input.Seqs) > MaxInputEvents):
		return refuse(causeInvalid, "A member gets between 1 and %d messages for a reply.", MaxInputEvents)
	}
	last := w.Input.Watermark
	for _, seq := range w.Input.Seqs {
		if seq <= last {
			return refuse(causeInvalid, "A member's input messages must be in log order and newer than its last read event.")
		}
		last = seq
	}
	// A routing task reads through the event before its message, so its outcome never moves its lead past the message it still answers
	if w.Seen < last || w.Seen < w.Source && !w.Routing {
		return refuse(causeInvalid, "After answering, a member's read position must cover its target message and its input messages.")
	}
	return checkBound(w.Files)
}

// What is kept of how a reply ended, or of why it waits
type Result struct {
	// Id the reply is known by where it was written, and its text
	Message string `json:"message,omitempty"`
	Text    string `json:"text,omitempty"`
	// Why it failed, and the word for the kind of failure, or why it waits
	Error  string `json:"error,omitempty"`
	Reason string `json:"reason,omitempty"`
	// Files the reply brought, and the members they are for, every member when none is named
	Files []File   `json:"files,omitempty"`
	To    []string `json:"to,omitempty"`
	// The text or the failure was cut to what the log keeps
	Truncated bool `json:"truncated,omitempty"`
	// The user may have it tried again
	Retryable bool `json:"retryable,omitempty"`
	// Seconds the reply was given, for one stopped at its limit
	Timeout int64 `json:"timeout,omitempty"`
}

// One reply a member owes, as the store keeps it
type Task struct {
	Identity
	Work Work
	// SHA-256 of the work as the file keeps it
	Digest string
	Status string
	// How often it was started, and how often a stop of it was asked
	Generation int64
	Cancels    int64
	// Lease it runs under: the host, the run of icebath and the generation of the lease, empty while it does not run
	RunAuthority string
	RunProcess   string
	RunLease     int64
	// Id of the stop that cancelled it or is stopping it
	Cancel string
	// Id it was settled under and whether it settled or failed, both empty until it did
	Settlement string
	Outcome    string
	// How it ended or why it waits, nil for none
	Result *Result
	// When it was made, last changed, last started, ended or put off, and found lost, each zero for never
	Created, Updated, Started, Finished, Lost time.Time
	// The result as the file keeps it, which settling it the same way again is told by
	kept string
}

// Where the reply of the task stands in its discussion, as the events of the reply say it
func (t Task) Coordinates() Coordinates {
	return Coordinates{Discussion: t.Work.Discussion, Thread: t.Thread, Member: t.Work.Member, Index: t.Work.Index, Round: t.Work.Round,
		Task: t.Task, Turn: t.Turn}
}

// One try at a task: the generation the room's lease holder started, which alone may settle it
type Attempt struct {
	Identity
	Lease      Lease
	Generation int64
	Cancels    int64
}

// Refusal of a task that is no longer the running try the attempt started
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
	// Order tasks go in: by the message they answer, then as they were made
	taskOrder = "ORDER BY source_seq, created_at, id"
	// What a task that ends settled or failed is set to, and one that is cancelled
	settleSet = "status = ?, settlement_id = ?, settlement = ?, result = ?, ended_at = ?, updated_at = ?"
	cancelSet = "status = 'cancelled', cancels = ?, cancel_id = ?, ended_at = ?, updated_at = ?"
	// What a task that goes back to the queue is set to
	requeueSet = "status = 'queued', run_authority = NULL, run_process = NULL, run_lease = NULL, started_at = NULL, updated_at = ?"
	// What a task must still be for a change fenced on its tries and stops, and on the lease it runs under as well
	tries    = "generation = ? AND cancels = ?"
	runFence = tries + " AND run_authority = ? AND run_process = ? AND run_lease = ?"
)

// The work as the file keeps it, and its digest
func (w Work) encoded() (string, string, error) {
	encoded, err := json.Marshal(w)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256(encoded)
	return string(encoded), hex.EncodeToString(sum[:]), nil
}

// The task a row holds, refused when its work is not what it was written as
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
	damaged := refuse(causeTaskTaken, "The stored reply %s in the room %s is corrupt, so it was not changed.", task.Task,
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

// Tasks a query gives, in its order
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

// Task the identity names as the querier reads it: ErrNoTask for none, ErrTaskTaken for one of its id that is another turn's
func taskOf(ctx context.Context, q sqlitex.Querier, identity Identity) (Task, error) {
	task, err := scanTask(q.QueryRowContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE room_id = ? AND id = ?`, identity.Room,
		identity.Task))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return Task{}, ErrNoTask
	case err != nil:
		return Task{}, err
	case task.Identity != identity:
		return Task{}, refuse(causeTaskTaken, "The room's task %s belongs to another turn.", identity.Task)
	}
	return task, nil
}

// One fenced change of a task
type move struct {
	// What the row is set to, and what fills that given the time of the write
	set  string
	sets func(now int64) []any
	// What the row must still be for the change to land, beyond its room and id, and what fills that
	fence  string
	fenced []any
	// Lease that must hold the room for the change to be made. A change made before is told so whoever holds the room by now
	lease *Lease
	// binding is the room's required host and epoch, for a change that does not need a lease
	binding *Binding
	// Whether the task is as the change leaves it already, so nothing is left to do. A refusal when it ended another way
	done func(task Task) (bool, error)
	// Refusal of a task the change does not apply to as it stands
	guard func(task Task) error
}

// Makes the change in one write: the task as it stands after, or as it stood when the change was made before. ErrStaleTask when the
// task moved on first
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

// Refusal of a task that does not stand as a change fenced on its standing, its tries and its stops expects
func standing(status string, generation, cancels int64) func(task Task) error {
	return func(task Task) error {
		if task.Status != status || task.Generation != generation || task.Cancels != cancels {
			return ErrStaleTask
		}
		return nil
	}
}

// Whether the task was cancelled, or is being stopped, under the id of the stop already
func stopped(status, cancel string) func(task Task) (bool, error) {
	return func(task Task) (bool, error) {
		return task.Status == status && task.Cancel == cancel, nil
	}
}

// What settling a task writes of its result, and whether a task was settled so already. A refusal for a settlement that is not well
// formed
func settling(id, outcome string, result Result) (string, func(task Task) (bool, error), error) {
	if err := exact(id, "settlement id"); err != nil {
		return "", nil, err
	}
	if outcome != Settled && outcome != Failed {
		return "", nil, refuse(causeInvalid, "A reply ends settled or failed.")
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
		return "", nil, refuse(causeInvalid, "The stored reply outcome is over the %d byte limit.", maxResultBytes)
	}
	kept := string(encoded)
	return kept, func(task Task) (bool, error) {
		switch {
		case task.Settlement == "":
			return false, nil
		case task.Settlement == id && task.Outcome == outcome && task.kept == kept:
			return true, nil
		}
		return false, refuse(causeTaskTaken, "The reply already ended with another outcome, so this outcome was not saved.")
	}, nil
}

// What putting a task off writes of why, and whether a task is put off so already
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

// Refusal of tries and stops a change is fenced on that no task ever had
func counted(generation, cancels int64) error {
	if generation < 1 || cancels < 0 {
		return refuse(causeInvalid, "A reply change needs its try number, starting at 1, and its stop count.")
	}
	return nil
}

// Queues the task for its member, as long as the log of its room still ends at the event of the seq given, the newest the reply was
// planned from: ErrChanged once the log moved on, as a reply planned from an older log may be one the room has had since, or one a
// stop or a newer message did away with. The task as it stands when it was queued with the same work before, whatever the log holds
// by now. The member is one the room seats, and the message the task answers and those it hands over are in the log. ErrTaskTaken
// for an id or a turn that holds other work, ErrNoRoom for a room that is gone or disbanded
func (s *Store) Admit(ctx context.Context, identity Identity, work Work, after int64) (Task, error) {
	if err := identity.check(); err != nil {
		return Task{}, err
	}
	if after < 0 {
		return Task{}, refuse(causeInvalid, "A reply is planned from its room's log, either from the start or after one event.")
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
			return refuse(causeTaskTaken, "The room's task %s already has other work.", identity.Task)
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
			return refuse(causeInvalid, "A task's target user message and its input messages must be in its thread and in its room's "+
				"log.")
		}
		var bound bool
		if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM tasks WHERE room_id = ? AND thread_id = ? AND turn_id = ?)`,
			identity.Room, identity.Thread, identity.Turn).Scan(&bound); err != nil {
			return err
		}
		if bound {
			return refuse(causeTaskTaken, "The room's turn %s already belongs to another task.", identity.Turn)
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

// Starts the queued task under the lease as its next try. Only the first task of the queue starts, and none while an earlier one of
// the room runs, is being stopped or is lost: ErrTransition then, ErrStaleTask when a stop was asked of it since it was read
func (s *Store) Start(ctx context.Context, identity Identity, lease Lease, cancels int64) (Attempt, error) {
	if err := identity.check(); err != nil {
		return Attempt{}, err
	}
	if lease.Room != identity.Room || cancels < 0 {
		return Attempt{}, refuse(causeInvalid, "A task can only start under its room's lease.")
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
			return refuse(causeTransition, "The reply is %s, so it can't start.", task.Status)
		}
		var busy bool
		if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM tasks WHERE room_id = ? AND status IN ('running', 'stopping', `+
			`'indeterminate'))`, identity.Room).Scan(&busy); err != nil {
			return err
		}
		if busy {
			return refuse(causeTransition, "An earlier reply in the room is still running, so the next reply waits.")
		}
		var next string
		if err := t.QueryRowContext(ctx, `SELECT id FROM tasks WHERE room_id = ? AND status = 'queued' `+taskOrder+` LIMIT 1`,
			identity.Room).Scan(&next); err != nil {
			return err
		}
		if next != identity.Task {
			return refuse(causeTransition, "Another reply in the room goes first.")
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

// Ends the running try as settled or failed with its result, while the lease it started under still holds the room and no stop or
// later try came between. The task as it stands when it was settled so before. ErrStaleTask or ErrStaleLease otherwise, ErrTaskTaken
// when it ended another way
func (s *Store) Settle(ctx context.Context, attempt Attempt, settlement, outcome string, result Result) (Task, error) {
	kept, done, err := settling(settlement, outcome, result)
	if err != nil {
		return Task{}, err
	}
	lease := attempt.Lease
	if lease.Room != attempt.Room {
		return Task{}, refuse(causeInvalid, "A try can only be settled under its room's lease.")
	}
	return s.move(ctx, attempt.Identity, move{set: settleSet,
		sets:  func(now int64) []any { return []any{outcome, settlement, outcome, kept, now, now} },
		fence: "status = 'running' AND " + runFence, fenced: []any{attempt.Generation, attempt.Cancels, lease.Authority, lease.Process,
			lease.Generation}, lease: &lease, done: done, guard: attempt.guard})
}

// Ends a try that is being stopped as settled or failed, its result having come before the stop was acknowledged. The task as it
// stands when it was settled so before
func (s *Store) SettleStopping(ctx context.Context, identity Identity, lease Lease, generation, cancels int64, settlement, outcome string,
	result Result) (Task, error) {
	kept, done, err := settling(settlement, outcome, result)
	if err != nil {
		return Task{}, err
	}
	if generation < 1 || cancels < 1 || lease.Room != identity.Room {
		return Task{}, refuse(causeInvalid, "A try that is being stopped was started once and stopped once at least, in its own room.")
	}
	return s.move(ctx, identity, move{set: settleSet,
		sets:  func(now int64) []any { return []any{outcome, settlement, outcome, kept, now, now} },
		fence: "status = 'stopping' AND " + tries, fenced: []any{generation, cancels}, lease: &lease, done: done,
		guard: standing(Stopping, generation, cancels)})
}

// Ends a lost try as settled or failed, with the result found of it where it ran. The task as it stands when it was settled so
// before. Fenced on the room's host, so any icebath that found the result may keep it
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

// Ends a lost try as cancelled under the id of the stop, once it is known not to run anywhere. The task as it stands when that stop
// cancelled it before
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

// Puts a lost try back in the queue to be started again, which the user asks for knowing the member may answer twice
func (s *Store) Requeue(ctx context.Context, identity Identity, binding Binding, generation, cancels int64) (Task, error) {
	if err := counted(generation, cancels); err != nil {
		return Task{}, err
	}
	return s.move(ctx, identity, move{set: requeueSet + ", lost_at = NULL", sets: func(now int64) []any { return []any{now} },
		fence: "status = 'indeterminate' AND " + tries, fenced: []any{generation, cancels}, binding: &binding,
		guard: standing(Indeterminate, generation, cancels)})
}

// Takes a lost try up again under the lease, running as it was, for one found still going on elsewhere that the worker of the room
// follows from here: a try of a member of another icebath, whose run there outlives the icebath that started it. The try to follow
func (s *Store) Adopt(ctx context.Context, identity Identity, lease Lease, generation, cancels int64) (Attempt, error) {
	if err := counted(generation, cancels); err != nil {
		return Attempt{}, err
	}
	if lease.Room != identity.Room || generation < 1 {
		return Attempt{}, refuse(causeInvalid, "A lost try can only be resumed under its room's lease.")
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

// Puts a lost try off under the lease, for the word of why, so the replies after it go on and the user decides what becomes of it;
// the task as it stands when it was put off so before
func (s *Store) Defer(ctx context.Context, identity Identity, lease Lease, generation, cancels int64, reason string) (Task, error) {
	if err := exact(reason, "wait reason"); err != nil {
		return Task{}, err
	}
	if err := counted(generation, cancels); err != nil {
		return Task{}, err
	}
	if lease.Room != identity.Room {
		return Task{}, refuse(causeInvalid, "A try can only be deferred under its room's lease.")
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

// Puts a task that was put off back in the queue, as the user has it tried again
func (s *Store) RequeueDeferred(ctx context.Context, identity Identity, binding Binding, generation, cancels int64) (Task, error) {
	if err := counted(generation, cancels); err != nil {
		return Task{}, err
	}
	return s.move(ctx, identity, move{set: requeueSet + ", result = NULL, ended_at = NULL, lost_at = NULL",
		sets:  func(now int64) []any { return []any{now} },
		fence: "status = 'deferred' AND " + tries, fenced: []any{generation, cancels}, binding: &binding,
		guard: standing(Deferred, generation, cancels)})
}

// Puts the running try back in the queue under the lease it started under, for one its member never took or that was cut off as
// icebath stopped. The task as it stands when it was put back so before
func (s *Store) RequeueRunning(ctx context.Context, attempt Attempt) (Task, error) {
	lease := attempt.Lease
	if lease.Room != attempt.Room {
		return Task{}, refuse(causeInvalid, "A try can only be requeued under its room's lease.")
	}
	return s.move(ctx, attempt.Identity, move{set: requeueSet, sets: func(now int64) []any { return []any{now} },
		fence: "status = 'running' AND " + runFence, fenced: []any{attempt.Generation, attempt.Cancels, lease.Authority, lease.Process,
			lease.Generation}, lease: &lease, guard: attempt.guard, done: func(task Task) (bool, error) {
			return task.Status == Queued && task.Generation == attempt.Generation && task.Cancels == attempt.Cancels &&
				task.RunAuthority == "" && task.RunProcess == "" && task.RunLease == 0, nil
		}})
}

// Puts the running try off under the lease it started under, with why in words the room shows, for work that never reached its
// member. The task as it stands when it was put off so before
func (s *Store) DeferRunning(ctx context.Context, attempt Attempt, reason string) (Task, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" || utf8.RuneCountInString(reason) > maxReason {
		return Task{}, refuse(causeInvalid, "A wait reason can have up to %d characters.", maxReason)
	}
	lease := attempt.Lease
	if lease.Room != attempt.Room {
		return Task{}, refuse(causeInvalid, "A try can only be deferred under its room's lease.")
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

// DeferStopping puts off a try that is being stopped while where it runs can't confirm the stop, for the word of why, so the replies
// after it go on. It is never cancelled, as its run may still go on there. The task as it stands when it was put off so before
func (s *Store) DeferStopping(ctx context.Context, identity Identity, lease Lease, generation, cancels int64, reason string) (Task,
	error) {
	if err := exact(reason, "wait reason"); err != nil {
		return Task{}, err
	}
	if err := counted(generation, cancels); err != nil {
		return Task{}, err
	}
	if lease.Room != identity.Room {
		return Task{}, refuse(causeInvalid, "A try can only be deferred under its room's lease.")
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

// Cancels a task that waits in the queue or was put off, under the id of the stop. The task as it stands when that stop cancelled it
// before. ErrTransition for one that runs, which is stopped in two steps, or that ended
func (s *Store) Cancel(ctx context.Context, identity Identity, cancel string, cancels int64) (Task, error) {
	cancel, err := ident(cancel, "stop id")
	if err != nil {
		return Task{}, err
	}
	if cancels < 0 {
		return Task{}, refuse(causeInvalid, "A reply's stop count starts at 0.")
	}
	return s.move(ctx, identity, move{set: cancelSet, sets: func(now int64) []any { return []any{cancels + 1, cancel, now, now} },
		fence: "status IN ('queued', 'deferred') AND cancels = ?", fenced: []any{cancels}, done: stopped(Cancelled, cancel),
		guard: func(task Task) error {
			switch {
			case Ended(task.Status):
				return refuse(causeTransition, "The reply is %s already, so there is nothing to stop.", task.Status)
			case task.Status != Queued && task.Status != Deferred:
				return refuse(causeTransition, "The reply runs, so it is stopped where it runs first.")
			case task.Cancels != cancels:
				return ErrStaleTask
			}
			return nil
		}})
}

// Notes that a stop was asked of a try that runs or is lost, under the id of the stop, without saying it stopped. The task as it
// stands when that stop was noted before. ErrTransition for one that waits in the queue or ended
func (s *Store) BeginStop(ctx context.Context, identity Identity, cancel string, cancels int64) (Task, error) {
	cancel, err := ident(cancel, "stop id")
	if err != nil {
		return Task{}, err
	}
	if cancels < 0 {
		return Task{}, refuse(causeInvalid, "A reply's stop count starts at 0.")
	}
	return s.move(ctx, identity, move{set: "status = 'stopping', cancels = ?, cancel_id = ?, updated_at = ?",
		sets:  func(now int64) []any { return []any{cancels + 1, cancel, now} },
		fence: "status IN ('running', 'indeterminate') AND cancels = ?", fenced: []any{cancels}, done: stopped(Stopping, cancel),
		guard: func(task Task) error {
			switch {
			case Ended(task.Status) || task.Status == Queued:
				return refuse(causeTransition, "The reply is %s, so no stop is asked where it runs.", task.Status)
			case task.Cancels != cancels:
				return ErrStaleTask
			}
			return nil
		}})
}

// Cancels a try that is being stopped, once where it ran acknowledged the stop of that id. The task as it stands when it was
// cancelled so before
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

// Marks every running try of the room that the lease did not start as lost, without starting any again, and gives the tasks that wait
// in the queue and those that are lost, each in the order they go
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

// The task the identity names, as it stands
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

// The task made for the turn of the thread, whatever its id. false for none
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

// Every task of the room in the order they go, those of the standings named alone when any is
func (s *Store) Tasks(ctx context.Context, room string, standings ...string) ([]Task, error) {
	room, err := ident(room, "room id")
	if err != nil {
		return nil, err
	}
	args := []any{room}
	for _, status := range standings {
		if !statuses[status] {
			return nil, refuse(causeInvalid, "A reply is never %s.", status)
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

// How many tasks of the room stand each way, by standing, a standing no task has left out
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

// How the work of a room stands at a glance
type Standing struct {
	// Tasks that are not over, by how they stand
	Counts map[string]int
	// Approvals that wait for an answer
	Asks int
	// Its preparation failed too often and is left alone
	Stalled bool
	// Some run of icebath holds its lease now
	Held bool
}

// How the work of every room stands at a glance, by the id of the room, a room with nothing going on left out: what a list of rooms
// shows beside each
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

// Removes tasks of the room that ended and whose outcome is in the log: those past the number a room keeps, the newest staying, and
// those that ended longer ago than tasks are kept. How many went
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
		// The receipts of the runs elsewhere of the replies that go are of no use any more
		_, err = t.ExecContext(ctx, `DELETE FROM receipts WHERE room_id = ? AND task_id IN (`+marks(len(picked)-1)+`)`, picked...)
		return err
	})
	return gone, err
}
