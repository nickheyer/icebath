package board

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// Reopen restores a done or archived task (and its downstream dependents) to ready or todo, resetting failures and blocks.
func (s *Store) Reopen(ctx context.Context, id, reason, actor string) (Landed, error) {
	reason = strings.TrimSpace(reason)
	var landed Landed
	err := s.write(ctx, func(t *tx) error {
		landed = Landed{}
		task, err := t.task(id)
		if err != nil {
			return err
		}
		if task.Status != Done && task.Status != Archived {
			return moved(task, 0, "reopen")
		}
		open, err := t.open(id)
		if err != nil {
			return err
		}
		to := Ready
		if len(open) > 0 {
			to = Todo
		}
		result, err := t.Exec(`UPDATE tasks SET status = ?, claim = '', current_run = NULL, completed_at = NULL, failures = 0, `+
			`last_failure = '', block_kind = '', block_recurrences = 0, scheduled_until = NULL WHERE id = ? AND status = ?`, to, id, task.Status)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return moved(task, 0, "reopen")
		}
		payload := map[string]any{"status": to, "requested_status": Ready, "previous_status": task.Status, "actor": actor}
		if reason != "" {
			payload["reason"] = reason
		}
		if err := t.event(id, 0, EventStatus, payload); err != nil {
			return err
		}
		if err := t.invalidate(task, actor); err != nil {
			return err
		}
		if _, err := t.recompute(0); err != nil {
			return err
		}
		landed = Landed{Task: id, Status: to}
		return nil
	})
	return landed, err
}

// invalidate returns downstream dependents of ancestor to todo, cancelling any active runs after commit.
func (t *tx) invalidate(ancestor Task, actor string) error {
	rows, err := t.Query(`WITH RECURSIVE below(id) AS (SELECT child_id FROM task_links WHERE parent_id = ? UNION SELECT l.child_id `+
		`FROM task_links l JOIN below b ON l.parent_id = b.id) SELECT `+taskColumns+` FROM tasks WHERE id IN (SELECT id FROM below) `+
		`ORDER BY id`, ancestor.ID)
	if err != nil {
		return err
	}
	var descendants []Task
	for rows.Next() {
		task, err := scanTask(rows)
		if err != nil {
			rows.Close()
			return err
		}
		descendants = append(descendants, task)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	author := cmp.Or(strings.TrimSpace(actor), Source)
	for _, task := range descendants {
		if task.Status != Ready && task.Status != Review && task.Status != Running && task.Status != Done {
			continue
		}
		resume, closed := Ready, int64(0)
		switch task.Status {
		case Review:
			resume = Review
		case Running:
			if resume, err = t.lane(task); err != nil {
				return err
			}
		}
		result, err := t.Exec(`UPDATE tasks SET status = ?, completed_at = NULL, claim = '', current_run = NULL, failures = 0, `+
			`last_failure = '' WHERE id = ? AND status = ? AND current_run IS ?`, Todo, task.ID, task.Status, orNull(task.Run))
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			continue
		}
		if task.Status == Running {
			ended, err := t.end(task.Run, OutcomeReclaimed, fmt.Sprintf("Stopped because upstream task %s was reopened.", ancestor.ID), "", nil)
			if err != nil {
				return err
			}
			if ended {
				closed = task.Run
			}
			stopped := task
			t.later(func() { t.store.stop(stopped, stopped.Run, "An upstream dependency task was reopened on the board.") })
		}
		if err := t.event(task.ID, closed, EventInvalidated, map[string]any{"ancestor": ancestor.ID, "prior_status": task.Status,
			"new_status": Todo, "resume_status": resume}); err != nil {
			return err
		}
		if err := t.event(task.ID, closed, EventStatus, map[string]any{"status": Todo, "reason": "ancestor_reopened", "parent": ancestor.ID,
			"previous_status": task.Status, "resume_status": resume}); err != nil {
			return err
		}
		if _, err := t.comment(task.ID, author, fmt.Sprintf("Invalidated: ancestor %s was reopened. Retracted from '%s' to 'todo' (will resume "+
			"via '%s').", ancestor.ID, task.Status, resume)); err != nil {
			return err
		}
	}
	return nil
}

// Archive moves a task to archived, cancels any active run, and schedules workspace cleanup.
func (s *Store) Archive(ctx context.Context, id, actor string) (Landed, error) {
	var landed Landed
	err := s.write(ctx, func(t *tx) error {
		landed = Landed{}
		task, err := t.task(id)
		if err != nil {
			return err
		}
		if task.Status == Archived {
			return moved(task, 0, "archive")
		}
		result, err := t.Exec(`UPDATE tasks SET status = ?, claim = '', current_run = NULL, completed_at = COALESCE(completed_at, ?) `+
			`WHERE id = ? AND status = ?`, Archived, epoch(t.now), id, task.Status)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return moved(task, 0, "archive")
		}
		closed := int64(0)
		ended, err := t.end(task.Run, OutcomeReclaimed, "Closed because the task was archived while this run was open.", "", nil)
		if err != nil {
			return err
		}
		if ended {
			closed = task.Run
		}
		if err := t.event(id, closed, EventArchived, map[string]any{"previous_status": task.Status, "actor": actor}); err != nil {
			return err
		}
		if _, err := t.recompute(0); err != nil {
			return err
		}
		if task.Status == Running {
			t.later(func() { s.stop(task, task.Run, "Task archived on the board.") })
		}
		// Clean up the workspace even if the caller cancels after commit.
		t.later(func() { s.cleanup(context.WithoutCancel(ctx), id) })
		landed = Landed{Task: id, Run: closed, Status: Archived}
		return nil
	})
	return landed, err
}

// Delete permanently removes an archived task and its attachments, logs, and lock files.
func (s *Store) Delete(ctx context.Context, id, actor string) error {
	task, err := s.Task(ctx, id)
	if err != nil {
		return err
	}
	if task.Status != Archived {
		return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("task %s is %s, and only archived tasks can be deleted (run /kanban archive %s "+
			"first)", id, task.Status, id)}
	}
	// Clean up the workspace before deleting the task record so its path and kind remain available.
	s.cleanup(ctx, id)
	return s.write(ctx, func(t *tx) error {
		// The deleted event takes the next event ID and lives on in task_removals once the task's own events go with it, so a client
		// following the board learns of the deletion. The ID is never given out again.
		payload := map[string]any{"actor": actor}
		recorded, err := t.Exec(`INSERT INTO task_events (task_id, run_id, kind, payload, created_at) VALUES (?, NULL, ?, ?, ?)`, id,
			EventDeleted, jsonText(payload), t.now.Unix())
		if err != nil {
			return err
		}
		event, err := recorded.LastInsertId()
		if err != nil {
			return err
		}
		if _, err := t.Exec(`INSERT INTO task_removals (event_id, task_id, title, assignee, tenant, payload, created_at) `+
			`SELECT ?, id, title, assignee, tenant, ?, ? FROM tasks WHERE id = ?`, event, jsonText(payload), t.now.Unix(), id); err != nil {
			return err
		}
		result, err := t.Exec(`DELETE FROM tasks WHERE id = ? AND status = ?`, id, Archived)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			now, err := t.task(id)
			if err != nil {
				return err
			}
			return moved(now, 0, "delete")
		}
		t.later(func() {
			log.Info().Str("board", s.Slug()).Str("task", id).Str("actor", actor).Msg("Permanently deleted archived task")
			s.forget(id)
		})
		return nil
	})
}

// forget deletes leftover attachments, logs, and attempt lock files for a removed task.
func (s *Store) forget(id string) {
	if err := os.RemoveAll(filepath.Join(s.attachments(), id)); err != nil {
		log.Debug().Str("task", id).Err(err).Msg("Failed to remove attachments for deleted task")
	}
	logs, _ := filepath.Glob(s.LogPath(id) + "*")
	for _, path := range append(logs, s.lock(id)) {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Debug().Str("task", id).Str("path", path).Err(err).Msg("Failed to remove file for deleted task")
		}
	}
}

// Reclaim cancels a running task's attempt, resets failure counters, and returns it to todo or its retry lane.
func (s *Store) Reclaim(ctx context.Context, id, reason, actor string) (Landed, error) {
	reason = strings.TrimSpace(reason)
	var landed Landed
	err := s.write(ctx, func(t *tx) error {
		landed = Landed{}
		task, err := t.task(id)
		if err != nil {
			return err
		}
		if task.Status != Running {
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("task %s is %s, not running", id, task.Status)}
		}
		retry, err := t.lane(task)
		if err != nil {
			return err
		}
		open, err := t.open(id)
		if err != nil {
			return err
		}
		to := retry
		if len(open) > 0 {
			to = Todo
		}
		result, err := t.Exec(`UPDATE tasks SET status = ?, claim = '', current_run = NULL, failures = 0, last_failure = '' WHERE id = ? `+
			`AND status = ? AND current_run IS ?`, to, id, Running, orNull(task.Run))
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return moved(task, 0, "reclaim")
		}
		failure := fmt.Sprintf("Reclaimed by %s.", cmp.Or(strings.TrimSpace(actor), "a user"))
		if reason != "" {
			failure = fmt.Sprintf("Reclaimed by %s: %s", cmp.Or(strings.TrimSpace(actor), "a user"), reason)
		}
		closed := int64(0)
		ended, err := t.end(task.Run, OutcomeReclaimed, "", failure, map[string]any{"manual": true})
		if err != nil {
			return err
		}
		if ended {
			closed = task.Run
		}
		if err := t.event(id, closed, EventReclaimed, map[string]any{"manual": true, "reason": reason, "prev_claim": task.Claim,
			"retry_status": retry, "status": to, "actor": actor}); err != nil {
			return err
		}
		t.later(func() { s.stop(task, task.Run, "Task reclaimed on the board.") })
		landed = Landed{Task: id, Run: closed, Status: to}
		return nil
	})
	return landed, err
}

// Reconcile recovers orphaned running tasks with dead locks or missing open runs back to todo or their retry lane.
func (s *Store) Reconcile(ctx context.Context) (int, error) {
	var orphans []Task
	err := s.read(ctx, func(q sqlitex.Querier) error {
		orphans = nil
		rows, err := q.QueryContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE status = ? AND (claim = '' OR current_run IS NULL `+
			`OR current_run NOT IN (SELECT id FROM task_runs WHERE ended_at IS NULL)) ORDER BY id`, Running)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			task, err := scanTask(rows)
			if err != nil {
				return err
			}
			orphans = append(orphans, task)
		}
		return rows.Err()
	})
	if err != nil {
		return 0, err
	}
	reconciled := 0
	for _, orphan := range orphans {
		if s.Alive(orphan.ID) {
			continue
		}
		requeued, to := false, Ready
		err := s.write(ctx, func(t *tx) error {
			requeued, to = false, Ready
			run := Run{Task: orphan.ID}
			if orphan.Run != 0 {
				found, err := t.run(orphan.Run)
				if err != nil && !errors.Is(err, errNoRun) {
					return err
				}
				if err == nil {
					run = found
				}
			}
			retry := retryStatus(t, run)
			parents, err := t.open(orphan.ID)
			if err != nil {
				return err
			}
			if to = retry; len(parents) > 0 {
				to = Todo
			}
			result, err := t.Exec(`UPDATE tasks SET status = ?, claim = '', current_run = NULL, heartbeat_at = NULL WHERE id = ? AND status = ? `+
				`AND claim = ? AND current_run IS ?`, to, orphan.ID, Running, orphan.Claim, orNull(orphan.Run))
			if err != nil {
				return err
			}
			if n, _ := result.RowsAffected(); n == 0 {
				return nil
			}
			payload := map[string]any{"reason": "orphaned_running", "claim": orphan.Claim, "retry_status": retry, "status": to,
				"now": t.now.Unix()}
			rows, err := t.Query(`SELECT id FROM task_runs WHERE task_id = ? AND ended_at IS NULL ORDER BY id`, orphan.ID)
			if err != nil {
				return err
			}
			var left []int64
			for rows.Next() {
				var id int64
				if err := rows.Scan(&id); err != nil {
					rows.Close()
					return err
				}
				left = append(left, id)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			closed := int64(0)
			for _, id := range left {
				if _, err := t.end(id, OutcomeReclaimed, "", "orphaned running card (broken claim bookkeeping)", payload); err != nil {
					return err
				}
				closed = id
			}
			if _, err := t.comment(orphan.ID, "dispatcher", "reconciliation: card was 'running' with no valid claim (dead/gone worker), "+
				"requeued to "+to); err != nil {
				return err
			}
			if err := t.event(orphan.ID, closed, EventReconciled, payload); err != nil {
				return err
			}
			requeued = true
			return nil
		})
		if err != nil {
			return reconciled, err
		}
		if requeued {
			reconciled++
			log.Info().Str("board", s.Slug()).Str("task", orphan.ID).Str("claim", orphan.Claim).Str("status", to).
				Msg("Requeued orphaned running task")
		}
	}
	return reconciled, nil
}

// Note records an event on task, deduplicating against the latest event when once is true.
func (s *Store) Note(ctx context.Context, id string, run int64, kind string, payload map[string]any, once bool) error {
	return s.write(ctx, func(t *tx) error {
		if _, err := t.task(id); err != nil {
			return err
		}
		if once {
			var last string
			err := t.QueryRow(`SELECT kind FROM task_events WHERE task_id = ? ORDER BY id DESC LIMIT 1`, id).Scan(&last)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if last == kind {
				return nil
			}
		}
		return t.event(id, run, kind, payload)
	})
}
