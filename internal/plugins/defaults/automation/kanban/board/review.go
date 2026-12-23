package board

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// ReviewRequest describes a request to move a task into review.
type ReviewRequest struct {
	Run       int64
	Force     bool
	Summary   string
	Reviewer  string
	Metadata  map[string]any
	Artifacts []string
	Actor     string
}

// RequestReview moves a task to review, assigns the reviewer, preserves artifacts, and closes any active run.
func (s *Store) RequestReview(ctx context.Context, id string, request ReviewRequest) (Landed, []Attachment, error) {
	summary, metadata := strings.TrimSpace(redact.Text("", request.Summary, redact.Mode{Force: true, Read: true, Secret: true})),
		scrubbed(request.Metadata)
	// Normalize reviewer profile names to lowercase.
	reviewer := strings.ToLower(strings.TrimSpace(request.Reviewer))
	seen, err := s.Task(ctx, id)
	if err != nil {
		return Landed{}, nil, err
	}
	if seen.Status != Ready && seen.Status != Running || request.Run != 0 && seen.Run != request.Run {
		return Landed{}, nil, moved(seen, request.Run, "request review")
	}
	if err := s.busy(seen, request.Run, request.Force); err != nil {
		return Landed{}, nil, err
	}
	artifacts := s.declared(seen, request.Artifacts, metadata, summary)
	kept, err := s.preserve(ctx, seen, artifacts, "kanban_request_review")
	if err != nil {
		return Landed{}, nil, err
	}
	if len(artifacts) > 0 {
		metadata["artifacts"] = s.swapped(seen, artifacts, kept)
	}
	var landed Landed
	err = s.write(ctx, func(t *tx) error {
		landed = Landed{}
		task, err := t.task(id)
		if err != nil {
			return err
		}
		if task.Status != Ready && task.Status != Running || request.Run != 0 && task.Run != request.Run {
			return moved(task, request.Run, "request review")
		}
		if err := s.busy(task, request.Run, request.Force); err != nil {
			return err
		}
		open, err := t.open(id)
		if err != nil {
			return err
		}
		if len(open) > 0 {
			return waiting(id, open)
		}
		to := reviewer
		if to == "" {
			prior, ok, err := t.reviewer(id)
			if err != nil {
				return err
			}
			if !ok {
				return &Refusal{Kind: RefusedReviewer, Message: fmt.Sprintf("no prior reviewer on record for task %s. Specify a reviewer profile",
					id)}
			}
			to = prior
		}
		implementer := ""
		if task.Run != 0 {
			run, err := t.run(task.Run)
			if err != nil {
				return err
			}
			implementer = run.Profile
		}
		if implementer == "" && task.Assignee != to {
			implementer = task.Assignee
		}
		lane, err := t.lane(task)
		if err != nil {
			return err
		}
		query, args := `UPDATE tasks SET status = ?, claim = '', current_run = NULL WHERE id = ? AND status = ? AND current_run IS ?`,
			[]any{Review, id, task.Status, orNull(task.Run)}
		if to != "" {
			query, args = `UPDATE tasks SET status = ?, claim = '', current_run = NULL, assignee = ? WHERE id = ? AND status = ? `+
				`AND current_run IS ?`, []any{Review, to, id, task.Status, orNull(task.Run)}
		}
		result, err := t.Exec(query, args...)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return moved(task, request.Run, "request review")
		}
		closed := task.Run
		ended, err := t.end(task.Run, OutcomeReview, summary, "", metadata)
		if err != nil {
			return err
		}
		if !ended {
			closed = 0
			if summary != "" || len(metadata) > 0 {
				worker := task
				worker.Assignee = implementer
				if closed, err = t.synthesize(worker, lane, OutcomeReview, summary, metadata); err != nil {
					return err
				}
			}
		}
		payload := map[string]any{"summary": strs.Nullable(strings.TrimSpace(summary)), "implementer": strs.Nullable(implementer),
			"reviewer": strs.Nullable(to), "actor": request.Actor}
		if paths, ok := metadata["artifacts"].([]string); ok && len(paths) > 0 {
			payload["artifacts"] = paths
		}
		if err := t.event(id, closed, EventReview, payload); err != nil {
			return err
		}
		if request.Run == 0 && task.Status == Running {
			t.later(func() { s.stop(task, task.Run, "Task sent to review on the board.") })
		}
		landed = Landed{Task: id, Run: closed, Status: Review}
		return nil
	})
	if err != nil {
		s.discard(ctx, kept)
		return Landed{}, nil, err
	}
	return landed, kept, nil
}

// RequestChanges rejects a task during an active review run and returns it to the implementer.
func (s *Store) RequestChanges(ctx context.Context, id string, run int64, reason, actor string) (Landed, string, error) {
	reason = strings.TrimSpace(redact.Text("", reason, redact.Mode{Force: true, Read: true, Secret: true}))
	if reason == "" {
		return Landed{}, "", errors.New("Specify required changes before returning the task to its implementer.")
	}
	var landed Landed
	implementer := ""
	err := s.write(ctx, func(t *tx) error {
		landed, implementer = Landed{}, ""
		task, err := t.task(id)
		if err != nil {
			return err
		}
		if task.Status != Running || task.Run == 0 {
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("task %s is %s, not in an active review run", id, task.Status)}
		}
		if run != 0 && task.Run != run {
			return moved(task, run, "request changes")
		}
		if err := s.busy(task, run, false); err != nil {
			return err
		}
		open, err := t.run(task.Run)
		if err != nil {
			return err
		}
		if open.Lane != Review {
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("run %d on task %s was not claimed from review. Use block if the "+
				"task is waiting on something", task.Run, id)}
		}
		var text string
		err = t.QueryRow(`SELECT payload FROM task_events WHERE task_id = ? AND kind = ? ORDER BY id DESC LIMIT 1`, id, EventReview).Scan(&text)
		if errors.Is(err, sql.ErrNoRows) {
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("task %s has no prior review event identifying an implementer", id)}
		}
		if err != nil {
			return err
		}
		back, _ := jsonMap(text)["implementer"].(string)
		if back = strings.TrimSpace(back); back == "" {
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("review handoff for task %s has no implementer recorded. Run "+
				"/kanban assign and then reopen review", id)}
		}
		parents, err := t.open(id)
		if err != nil {
			return err
		}
		to := Ready
		if len(parents) > 0 {
			to = Todo
		}
		result, err := t.Exec(`UPDATE tasks SET status = ?, assignee = ?, claim = '', current_run = NULL WHERE id = ? AND status = ? `+
			`AND current_run = ?`, to, back, id, Running, task.Run)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("task %s changed concurrently while requesting changes", id)}
		}
		if _, err := t.end(task.Run, OutcomeChanges, reason, "", nil); err != nil {
			return err
		}
		if err := t.event(id, task.Run, EventChanges, map[string]any{"reason": reason, "implementer": back,
			"reviewer": strs.Nullable(task.Assignee), "status": to, "actor": actor}); err != nil {
			return err
		}
		landed, implementer = Landed{Task: id, Run: task.Run, Status: to}, back
		return nil
	})
	return landed, implementer, err
}

// ReopenReview returns a task in review back to its implementer in ready or todo.
func (s *Store) ReopenReview(ctx context.Context, id, reason, actor string) (Landed, error) {
	reason = strings.TrimSpace(redact.Text("", reason, redact.Mode{Force: true, Read: true, Secret: true}))
	var landed Landed
	err := s.write(ctx, func(t *tx) error {
		landed = Landed{}
		task, err := t.task(id)
		if err != nil {
			return err
		}
		if task.Status != Review {
			return moved(task, 0, "reopen review")
		}
		if _, err := t.end(task.Run, OutcomeReclaimed, "Closed because the review was reopened while this run was open.", "", nil); err != nil {
			return err
		}
		open, err := t.open(id)
		if err != nil {
			return err
		}
		to := Ready
		if len(open) > 0 {
			to = Todo
		}
		var text string
		err = t.QueryRow(`SELECT payload FROM task_events WHERE task_id = ? AND kind = ? ORDER BY id DESC LIMIT 1`, id, EventReview).Scan(&text)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		implementer, _ := jsonMap(text)["implementer"].(string)
		implementer = strings.TrimSpace(implementer)
		query, args := `UPDATE tasks SET status = ?, claim = '', current_run = NULL WHERE id = ? AND status = ?`, []any{to, id, Review}
		if implementer != "" {
			query, args = `UPDATE tasks SET status = ?, claim = '', current_run = NULL, assignee = ? WHERE id = ? AND status = ?`,
				[]any{to, implementer, id, Review}
		}
		result, err := t.Exec(query, args...)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return moved(task, 0, "reopen review")
		}
		payload := map[string]any{"status": to, "actor": actor}
		if implementer != "" {
			payload["implementer"] = implementer
		}
		if reason != "" {
			payload["reason"] = reason
		}
		if err := t.event(id, 0, EventReviewReopened, payload); err != nil {
			return err
		}
		landed = Landed{Task: id, Status: to}
		return nil
	})
	return landed, err
}

// reviewer returns the reviewer profile from the most recent changes_requested event, or "" and true if absent.
func (t *tx) reviewer(task string) (string, bool, error) {
	var run int64
	err := t.QueryRow(`SELECT id FROM task_runs WHERE task_id = ? AND outcome = ? ORDER BY id DESC LIMIT 1`, task, OutcomeChanges).Scan(&run)
	if errors.Is(err, sql.ErrNoRows) {
		return "", true, nil
	}
	if err != nil {
		return "", false, err
	}
	var text string
	err = t.QueryRow(`SELECT payload FROM task_events WHERE task_id = ? AND kind = ? AND run_id = ? ORDER BY id DESC LIMIT 1`, task,
		EventChanges, run).Scan(&text)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}
	reviewer, _ := jsonMap(text)["reviewer"].(string)
	reviewer = strings.TrimSpace(reviewer)
	return reviewer, reviewer != "", nil
}
