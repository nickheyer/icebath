package board

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// A hand-off of the task to review: the run it closes, zero for a caller that holds none, which force lets close the run of a live attempt;
// what was done and how it was checked, who reviews it, and the facts and files that go with it
type ReviewRequest struct {
	Run       int64
	Force     bool
	Summary   string
	Reviewer  string
	Metadata  map[string]any
	Artifacts []string
	Actor     string
}

// Hands a ready or running task to review, given to the reviewer named, otherwise to the one whose review last sent it back. The files it
// names inside its scratch workspace are kept as attachments first, which it gives back. It never counts toward a block loop
func (s *Store) RequestReview(ctx context.Context, id string, request ReviewRequest) (Landed, []Attachment, error) {
	summary, metadata := strings.TrimSpace(redact.Text("", request.Summary, redact.Mode{Force: true, Read: true, Secret: true})),
		scrubbed(request.Metadata)
	// A profile is named in lower case, so a review given to Coder is one of coder
	reviewer := strings.ToLower(strings.TrimSpace(request.Reviewer))
	seen, err := s.Task(ctx, id)
	if err != nil {
		return Landed{}, nil, err
	}
	if seen.Status != Ready && seen.Status != Running || request.Run != 0 && seen.Run != request.Run {
		return Landed{}, nil, moved(seen, request.Run, "go to review")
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
			return moved(task, request.Run, "go to review")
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
				return &Refusal{Kind: RefusedReviewer, Message: fmt.Sprintf("the last review that sent the task %s back for changes has no "+
					"reviewer on record, so give the reviewer to assign", id)}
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
			return moved(task, request.Run, "go to review")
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
			t.later(func() { s.stop(task, task.Run, "The task was sent to review on the task board.") })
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

// Sends a task a review runs back to its implementer with the changes to make, to ready or to todo while a parent is open, never counting
// toward a block loop. The implementer
func (s *Store) RequestChanges(ctx context.Context, id string, run int64, reason, actor string) (Landed, string, error) {
	reason = strings.TrimSpace(redact.Text("", reason, redact.Mode{Force: true, Read: true, Secret: true}))
	if reason == "" {
		return Landed{}, "", errors.New("Say what has to change before the task goes back to its implementer.")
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
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("the task %s is %s, not in a review run, so it can't be sent back for "+
				"changes", id, task.Status)}
		}
		if run != 0 && task.Run != run {
			return moved(task, run, "send the task back for changes")
		}
		if err := s.busy(task, run, false); err != nil {
			return err
		}
		open, err := t.run(task.Run)
		if err != nil {
			return err
		}
		if open.Lane != Review {
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("the run %d on the task %s was not claimed from review, so it can't send the "+
				"task back for changes. Block the task if it is waiting on something", task.Run, id)}
		}
		var text string
		err = t.QueryRow(`SELECT payload FROM task_events WHERE task_id = ? AND kind = ? ORDER BY id DESC LIMIT 1`, id, EventReview).Scan(&text)
		if errors.Is(err, sql.ErrNoRows) {
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("the task %s was never sent to review, so there is no implementer to "+
				"send it back to", id)}
		}
		if err != nil {
			return err
		}
		back, _ := jsonMap(text)["implementer"].(string)
		if back = strings.TrimSpace(back); back == "" {
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("the review handoff for the task %s has no implementer, so it can't be "+
				"sent back. Assign the task to a profile with /kanban assign, then reopen the review", id)}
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
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("the task %s changed while it was sent back for changes", id)}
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

// Sends a task waiting for review back to its implementer for changes, to ready or to todo while a parent is open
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
			return moved(task, 0, "be sent back from review")
		}
		if _, err := t.end(task.Run, OutcomeReclaimed, "Closed as the review was reopened while this run was still open.", "", nil); err != nil {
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
			return moved(task, 0, "be sent back from review")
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

// Reviewer of the review that last sent the task back for changes, false when that review left none on record. Empty and true for a task
// no review sent back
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
