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

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// Brings a done or archived task back, the tasks that build on it with it; it starts over, its failures, blocks and wake time forgotten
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
			return moved(task, 0, "be reopened")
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
			return moved(task, 0, "be reopened")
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

// Takes every task that builds on the reopened one back to todo when it is ready, in review, running or done, its failures forgotten, with
// where it resumes from and a comment saying why: a running one has its run closed and its attempt stopped once the change committed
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
			ended, err := t.end(task.Run, OutcomeReclaimed, fmt.Sprintf("Stopped as the task %s it builds on was reopened.", ancestor.ID), "", nil)
			if err != nil {
				return err
			}
			if ended {
				closed = task.Run
			}
			stopped := task
			t.later(func() { t.store.stop(stopped, stopped.Run, "A task it builds on was reopened on the task board.") })
		}
		if err := t.event(task.ID, closed, EventInvalidated, map[string]any{"ancestor": ancestor.ID, "prior_status": task.Status,
			"new_status": Todo, "resume_status": resume}); err != nil {
			return err
		}
		if err := t.event(task.ID, closed, EventStatus, map[string]any{"status": Todo, "reason": "ancestor_reopened", "parent": ancestor.ID,
			"previous_status": task.Status, "resume_status": resume}); err != nil {
			return err
		}
		if _, err := t.comment(task.ID, author, fmt.Sprintf("Invalidated: ancestor %s was reopened; retracted from '%s' to 'todo' (will resume "+
			"via '%s').", ancestor.ID, task.Status, resume)); err != nil {
			return err
		}
	}
	return nil
}

// Takes the task off the board, stopping the attempt that runs it and removing its workspace when nothing else needs it; it can be reopened
func (s *Store) Archive(ctx context.Context, id, actor string) (Landed, error) {
	var landed Landed
	err := s.write(ctx, func(t *tx) error {
		landed = Landed{}
		task, err := t.task(id)
		if err != nil {
			return err
		}
		if task.Status == Archived {
			return moved(task, 0, "be archived")
		}
		result, err := t.Exec(`UPDATE tasks SET status = ?, claim = '', current_run = NULL, completed_at = COALESCE(completed_at, ?) `+
			`WHERE id = ? AND status = ?`, Archived, epoch(t.now), id, task.Status)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return moved(task, 0, "be archived")
		}
		closed := int64(0)
		ended, err := t.end(task.Run, OutcomeReclaimed, "The task was archived while this run was still going.", "", nil)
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
			t.later(func() { s.stop(task, task.Run, "The task was archived on the task board.") })
		}
		// The workspace goes even when the caller stops waiting once the task is archived
		t.later(func() { s.cleanup(context.WithoutCancel(ctx), id) })
		landed = Landed{Task: id, Run: closed, Status: Archived}
		return nil
	})
	return landed, err
}

// Deletes an archived task for good, its files with it
func (s *Store) Delete(ctx context.Context, id, actor string) error {
	task, err := s.Task(ctx, id)
	if err != nil {
		return err
	}
	if task.Status != Archived {
		return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("the task %s is %s, and only an archived task is deleted; /kanban archive %s "+
			"takes it off the board first", id, task.Status, id)}
	}
	// The workspace goes while the task is still on the board to say what it was
	s.cleanup(ctx, id)
	return s.write(ctx, func(t *tx) error {
		result, err := t.Exec(`DELETE FROM tasks WHERE id = ? AND status = ?`, id, Archived)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			now, err := t.task(id)
			if err != nil {
				return err
			}
			return moved(now, 0, "be deleted")
		}
		t.later(func() {
			log.Info().Str("board", s.Slug()).Str("task", id).Str("actor", actor).Msg("Deleted an archived task of the board for good")
			s.forget(id)
		})
		return nil
	})
}

// Removes the files a deleted task left: its attachments, its logs and the lock file of its attempts
func (s *Store) forget(id string) {
	if err := os.RemoveAll(filepath.Join(s.attachments(), id)); err != nil {
		log.Debug().Str("task", id).Err(err).Msg("The attachments of a deleted task were not removed")
	}
	logs, _ := filepath.Glob(s.LogPath(id) + "*")
	for _, path := range append(logs, s.lock(id)) {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Debug().Str("task", id).Str("path", path).Err(err).Msg("A file of a deleted task was not removed")
		}
	}
}

// Stops the attempt that holds the task and puts it back in ready or review, in todo while a parent is open, its failures forgotten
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
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("the task %s is %s, so no worker holds it", id, task.Status)}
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
			return moved(task, 0, "be reclaimed")
		}
		failure := fmt.Sprintf("Reclaimed by %s.", cmp.Or(strings.TrimSpace(actor), "a person"))
		if reason != "" {
			failure = fmt.Sprintf("Reclaimed by %s: %s", cmp.Or(strings.TrimSpace(actor), "a person"), reason)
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
		t.later(func() { s.stop(task, task.Run, "The task was reclaimed on the task board.") })
		landed = Landed{Task: id, Run: closed, Status: to}
		return nil
	})
	return landed, err
}

// Puts back running tasks no attempt holds and no run explains in the column their run was claimed from, in todo while a parent is open,
// every run of them still open closed; how many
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
			if _, err := t.comment(orphan.ID, "dispatcher", "reconciliation: card was 'running' with no valid claim (dead/gone worker) — "+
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
				Msg("Put a running task no worker held back where it waits for work")
		}
	}
	return reconciled, nil
}

// Records an event a pass notes of a task, once when the newest event of the task is already of the kind and asked so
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
