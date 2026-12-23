package board

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// ErrClaimed indicates another worker already claimed the task.
var ErrClaimed = errors.New("Another worker already claimed the task.")

// Claim transitions a ready or review task to running and opens a new run, returning ErrClaimed on contention.
func (s *Store) Claim(ctx context.Context, id, claim string) (Run, error) {
	return s.claim(ctx, id, cmp.Or(claim, Owner()), 0)
}

// Default and longest leases for a hand claim.
const (
	HoldLease    = 15 * time.Minute
	HoldLeaseMax = 7 * 24 * time.Hour
)

// Hold claims a ready or review task by hand for someone working it outside icebath, such as a person or an external worker. The run
// carries a lease that each heartbeat renews, and when the lease runs out the dispatcher releases the task as a failed attempt. The claim
// names the holder so the run shows who took it.
func (s *Store) Hold(ctx context.Context, id, holder string, lease time.Duration) (Run, error) {
	if lease <= 0 {
		lease = HoldLease
	}
	return s.claim(ctx, id, HandClaim+cmp.Or(strings.TrimSpace(holder), "user")+"@"+Owner(), min(lease, HoldLeaseMax))
}

// HandClaim prefixes the claim of a run taken by hand with Hold.
const HandClaim = "hand:"

// claim opens a run for id under claim, with a renewable lease when lease is positive.
func (s *Store) claim(ctx context.Context, id, claim string, lease time.Duration) (Run, error) {
	var run Run
	var refused error
	err := s.write(ctx, func(t *tx) error {
		run, refused = Run{}, nil
		task, err := t.task(id)
		if err != nil {
			return err
		}
		if task.Status != Ready && task.Status != Review || task.Claim != "" {
			return ErrClaimed
		}
		open, err := t.open(id)
		if err != nil {
			return err
		}
		if len(open) > 0 {
			result, err := t.Exec(`UPDATE tasks SET status = ? WHERE id = ? AND status = ? AND claim = ''`, Todo, id, task.Status)
			if err != nil {
				return err
			}
			if n, _ := result.RowsAffected(); n > 0 {
				kind, payload := EventClaimRejected, map[string]any{"reason": "parents_not_done", "parent": open[0].ID}
				if task.Status == Review {
					kind, payload = EventDependency, map[string]any{"reason": "parent_reopened", "source_status": Review, "parent": open[0].ID}
				}
				if err := t.event(id, 0, kind, payload); err != nil {
					return err
				}
			}
			refused = waiting(id, open)
			return nil
		}
		if _, err := t.end(task.Run, OutcomeReclaimed, "Closed because the task was re-claimed while this run was open.", "", nil); err != nil {
			return err
		}
		result, err := t.Exec(`UPDATE tasks SET status = ?, claim = ?, started_at = COALESCE(started_at, ?), current_run = NULL `+
			`WHERE id = ? AND status = ? AND claim = ''`, Running, claim, epoch(t.now), id, task.Status)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return ErrClaimed
		}
		var expires any
		if lease > 0 {
			expires = epoch(t.now.Add(lease))
		}
		added, err := t.Exec(`INSERT INTO task_runs (task_id, profile, lane, claim, max_runtime, lease, expires, started_at) `+
			`VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, id, task.Assignee, task.Status, claim, int64(task.MaxRuntime/time.Second), int64(lease/time.Second),
			expires, epoch(t.now))
		if err != nil {
			return err
		}
		opened, err := added.LastInsertId()
		if err != nil {
			return err
		}
		if _, err := t.Exec(`UPDATE tasks SET current_run = ? WHERE id = ?`, opened, id); err != nil {
			return err
		}
		payload := map[string]any{"claim": claim, "run_id": opened}
		if lease > 0 {
			payload["expires"] = t.now.Add(lease).Unix()
		}
		if task.Status == Review {
			payload["source_status"] = Review
		}
		if err := t.event(id, opened, EventClaimed, payload); err != nil {
			return err
		}
		if run, err = t.run(opened); err != nil {
			return err
		}
		t.fire(task.Assignee, id, hooks.BoardTaskClaimed{Board: t.about(task), Assignee: task.Assignee, Run: opened})
		return nil
	})
	if err == nil && refused != nil {
		return Run{}, refused
	}
	return run, err
}

// Current returns the run record and whether it is currently the task's active open run.
func (s *Store) Current(ctx context.Context, id string, run int64) (Run, bool, error) {
	var found Run
	open := false
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		found, err = scanRun(q.QueryRowContext(ctx, `SELECT `+runColumns+` FROM task_runs WHERE id = ? AND task_id = ?`, run, id))
		if errors.Is(err, sql.ErrNoRows) {
			found = Run{}
			return nil
		}
		if err != nil {
			return err
		}
		var current sql.NullInt64
		if err := q.QueryRowContext(ctx, `SELECT current_run FROM tasks WHERE id = ?`, id).Scan(&current); err != nil &&
			!errors.Is(err, sql.ErrNoRows) {
			return err
		}
		open = current.Valid && current.Int64 == run && found.Ended.IsZero()
		return nil
	})
	return found, open, err
}

// Bind records the worker session ID on a run, emitting a spawned event and hook on first bind.
func (s *Store) Bind(ctx context.Context, id string, run int64, session string, resumes int) error {
	return s.write(ctx, func(t *tx) error {
		was, err := t.run(run)
		if err != nil {
			return err
		}
		if was.Task != id {
			return errNoRun
		}
		if _, err := t.Exec(`UPDATE task_runs SET session = ?, resumes = ? WHERE id = ?`, session, resumes, run); err != nil {
			return err
		}
		if was.Session != "" || session == "" {
			return nil
		}
		task, err := t.task(id)
		if err != nil {
			return err
		}
		if err := t.event(id, run, EventSpawned, map[string]any{"session": session, "workspace": task.Workspace.Path,
			"resumes": resumes}); err != nil {
			return err
		}
		t.fire(task.Assignee, id, hooks.BoardWorkerSpawned{Board: t.about(task), Assignee: task.Assignee, Run: run, Session: session,
			Workspace: task.Workspace.Path})
		return nil
	})
}

// Beat updates the task and run heartbeat timestamps and optionally records a heartbeat event.
func (s *Store) Beat(ctx context.Context, id string, run int64, note string, event bool) error {
	return s.write(ctx, func(t *tx) error {
		task, err := t.task(id)
		if err != nil {
			return err
		}
		current := cmp.Or(run, task.Run)
		result, err := t.Exec(`UPDATE tasks SET heartbeat_at = ? WHERE id = ? AND status = ? AND current_run IS ?`, epoch(t.now), id, Running,
			orNull(current))
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return moved(task, run, "record a heartbeat")
		}
		if current != 0 {
			// A heartbeat on a hand-claimed run also renews its lease.
			if _, err := t.Exec(`UPDATE task_runs SET heartbeat_at = ?, expires = CASE WHEN lease > 0 THEN ? + lease ELSE expires END `+
				`WHERE id = ?`, epoch(t.now), t.now.Unix(), current); err != nil {
				return err
			}
		}
		if !event {
			return nil
		}
		var payload map[string]any
		if note != "" {
			payload = map[string]any{"note": note}
		}
		return t.event(id, current, EventHeartbeat, payload)
	})
}

// Turned increments the goal turn count on an open run and records a goal_verdict event.
func (s *Store) Turned(ctx context.Context, id string, run int64, verdict, reason string) error {
	return s.write(ctx, func(t *tx) error {
		result, err := t.Exec(`UPDATE task_runs SET turns = turns + 1 WHERE id = ? AND task_id = ? AND ended_at IS NULL`, run, id)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			task, err := t.task(id)
			if err != nil {
				return err
			}
			return moved(task, run, "take another goal turn")
		}
		var turns int
		if err := t.QueryRow(`SELECT turns FROM task_runs WHERE id = ?`, run).Scan(&turns); err != nil {
			return err
		}
		return t.event(id, run, EventGoal, map[string]any{"verdict": verdict, "reason": reason, "turn": turns})
	})
}

// Alive reports whether any instance currently owns the task's attempt lock file.
func (s *Store) Alive(id string) bool {
	path := s.lock(id)
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return false
	}
	release, ok, err := fsx.TryLock(path)
	if err != nil {
		// Treat lock probe errors as alive so active attempts are not reclaimed prematurely.
		return true
	}
	if ok {
		release()
	}
	return !ok
}

// Held returns all tasks currently in the running status.
func (s *Store) Held(ctx context.Context) ([]Task, error) {
	var held []Task
	err := s.read(ctx, func(q sqlitex.Querier) error {
		held = nil
		rows, err := q.QueryContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE status = ? ORDER BY priority DESC, created_at, id`, Running)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			task, err := scanTask(rows)
			if err != nil {
				return err
			}
			held = append(held, task)
		}
		return rows.Err()
	})
	return held, err
}

// Resumable returns the most recent interrupted run with a session ID matching the active lane.
func (s *Store) Resumable(ctx context.Context, id string) (Run, bool, error) {
	var last Run
	ok := false
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		last, err = scanRun(q.QueryRowContext(ctx, `SELECT `+runColumns+` FROM task_runs WHERE task_id = ? AND ended_at IS NOT NULL `+
			`ORDER BY id DESC LIMIT 1`, id))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if last.Outcome != OutcomeInterrupted || last.Session == "" {
			return nil
		}
		var lane sql.NullString
		err = q.QueryRowContext(ctx, `SELECT r.lane FROM tasks t JOIN task_runs r ON r.id = t.current_run WHERE t.id = ?`, id).Scan(&lane)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		ok = !lane.Valid || lane.String == last.Lane
		return nil
	})
	if err != nil || !ok {
		return Run{}, false, err
	}
	return last, true, nil
}
