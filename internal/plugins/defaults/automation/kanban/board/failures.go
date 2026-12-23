package board

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/hooks"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// Ending describes the outcome of a worker attempt finalized by the dispatcher.
type Ending struct {
	Run     int64
	Outcome string
	// Error message saved on the run and task.
	Error string
	// Counts increments the consecutive failure count, and Trip forces an immediate sticky block.
	Counts, Trip bool
	// Infrastructure marks host/internal failures that never increment failure counts.
	Infrastructure bool
	// Lapsed marks a hand claim whose lease ran out. It counts as a failed attempt although its outcome is reclaimed, so an external
	// worker that keeps claiming and vanishing trips the failure limit.
	Lapsed bool
	// Default consecutive failure limit when the task has no limit set.
	Limit    int
	Metadata map[string]any
	// Extra fields merged into the recorded event payload.
	Detail map[string]any
}

// Settled reports the task state after settling an attempt.
type Settled struct {
	Status   string
	Failures int
	GaveUp   bool
}

// Outcomes exempt from consecutive failure counting.
var uncounted = []string{OutcomeInterrupted, OutcomeReclaimed, OutcomeStale, OutcomeRateLimited}

// Settle closes an open run, returning the task to todo/retry lane or blocking it if the failure limit is reached or Trip is set.
func (s *Store) Settle(ctx context.Context, id string, ending Ending) (Settled, error) {
	failure := strings.TrimSpace(ending.Error)
	var settled Settled
	err := s.write(ctx, func(t *tx) error {
		settled = Settled{}
		task, err := t.task(id)
		if err != nil {
			return err
		}
		if task.Status != Running || ending.Run == 0 || task.Run != ending.Run {
			return moved(task, ending.Run, "be settled")
		}
		run, err := t.run(ending.Run)
		if err != nil {
			return err
		}
		if !run.Ended.IsZero() || run.Outcome != "" {
			return moved(task, ending.Run, "be settled")
		}
		// A heartbeat that renewed the lease after the reaper read the run keeps the claim with its holder.
		if ending.Lapsed && (run.Lease <= 0 || t.now.Before(run.Expires)) {
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("the claim on task %s was renewed, so it was not released", id)}
		}
		retry := retryStatus(t, run)
		counts := ending.Counts && !ending.Infrastructure && (ending.Lapsed || !slices.Contains(uncounted, ending.Outcome))
		failures := task.Failures
		if counts {
			failures++
		}
		limit, source := task.MaxRetries, "task"
		if limit <= 0 {
			limit, source = ending.Limit, "dispatcher"
		}
		if limit <= 0 {
			limit = s.failureLimit()
		}
		tripped := !ending.Infrastructure && (ending.Trip || counts && failures >= limit)
		metadata := maps.Clone(ending.Metadata)
		if metadata == nil {
			metadata = map[string]any{}
		}
		metadata["failures"], metadata["retry_status"] = failures, retry
		payload := maps.Clone(ending.Detail)
		if payload == nil {
			payload = map[string]any{}
		}
		payload["error"], payload["failures"], payload["retry_status"] = failure, failures, retry
		status, outcome, kind := retry, ending.Outcome, ending.Outcome
		if tripped {
			status, outcome, kind = Blocked, OutcomeGaveUp, EventGaveUp
			metadata["trigger_outcome"], metadata["effective_limit"], metadata["limit_source"] = ending.Outcome, limit, source
			payload["trigger_outcome"], payload["effective_limit"], payload["limit_source"] = ending.Outcome, limit, source
			if ending.Trip {
				payload["sticky"] = true
			}
		} else {
			// Hold in todo if an incomplete parent dependency exists.
			open, err := t.open(id)
			if err != nil {
				return err
			}
			if len(open) > 0 {
				status, payload["status"] = Todo, Todo
			}
			if ending.Infrastructure {
				metadata["infrastructure"], payload["infrastructure"] = true, true
			}
			if ending.Outcome == OutcomeInterrupted {
				payload["resumes"] = run.Resumes
			}
			if violation, _ := metadata["protocol_violation"].(bool); violation {
				kind = EventViolation
			}
		}
		result, err := t.Exec(`UPDATE tasks SET status = ?, claim = '', current_run = NULL, failures = ?, `+
			`last_failure = COALESCE(NULLIF(?, ''), last_failure) WHERE id = ? AND status = ? AND current_run = ?`, status, failures, failure,
			id, Running, ending.Run)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return moved(task, ending.Run, "be settled")
		}
		if _, err := t.end(ending.Run, outcome, "", failure, metadata); err != nil {
			return err
		}
		if err := t.event(id, ending.Run, kind, payload); err != nil {
			return err
		}
		t.fire(task.Assignee, id, hooks.BoardWorkerExited{Board: t.about(task), Assignee: task.Assignee, Run: ending.Run, Session: run.Session,
			Kind: ending.Outcome, Outcome: outcome, Retry: retry})
		settled = Settled{Status: status, Failures: failures, GaveUp: tripped}
		return nil
	})
	return settled, err
}

// retryStatus returns the resume column for a run (review if claimed from review, otherwise ready or event history).
func retryStatus(t *tx, run Run) string {
	if run.Lane == Review {
		return Review
	}
	if run.ID == 0 && run.Task != "" {
		if resume, err := t.resume(run.Task); err == nil {
			return resume
		}
	}
	return Ready
}

// Pattern matching non-retryable authentication, quota, or billing errors.
var refusedWords = lazyRegexp(`(?i)\b(quota|rate[\s_\-]?limit|429|403|auth|authenticat(?:e|es|ed|ing|ion)|` +
	`authoriz(?:e|es|ed|ing|ation)|authoris(?:e|es|ed|ing|ation)|authz|unauthorized|forbidden|billing|subscription|access[\s_]denied|` +
	`permission[\s_]denied|invalid[\s_]api[\s_]key)\b`)

// Pattern matching GitHub pull request URLs in comments.
var pullLink = lazyRegexp(`(?i)https?://github\.com/[^/\s]+/[^/\s]+/pull/\d+`)

// Cooldown windows guarding against rapid re-dispatch after completion or active PR comments.
const (
	successWindow = time.Hour
	pullWindow    = 24 * time.Hour
)

// Guard returns a dispatch suppression reason (cooldown, auth failure, recent completion, or active PR), or empty if dispatchable.
func (s *Store) Guard(ctx context.Context, id, lane string, cooldown time.Duration) (string, error) {
	reason := ""
	err := s.read(ctx, func(q sqlitex.Querier) error {
		reason = ""
		var failure string
		err := q.QueryRowContext(ctx, `SELECT last_failure FROM tasks WHERE id = ?`, id).Scan(&failure)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoTask
		}
		if err != nil {
			return err
		}
		now := time.Now()
		var outcome, metadata string
		var ended int64
		err = q.QueryRowContext(ctx, `SELECT outcome, ended_at, metadata FROM task_runs WHERE task_id = ? AND ended_at IS NOT NULL `+
			`ORDER BY ended_at DESC, id DESC LIMIT 1`, id).Scan(&outcome, &ended, &metadata)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		cooling := cooldown > 0 && now.Sub(time.Unix(ended, 0)) < cooldown
		if infrastructure, _ := jsonMap(metadata)["infrastructure"].(bool); outcome == OutcomeSpawnFailed && infrastructure && cooling {
			reason = "infrastructure_cooldown"
			return nil
		}
		if outcome == OutcomeRateLimited {
			if cooling {
				reason = "rate_limit_cooldown"
			}
			return nil
		}
		// Ignore trailing worker output when checking for provider auth/quota errors.
		head, _, _ := strings.Cut(failure, LastOutput)
		if head != "" && outcome != OutcomeCrashed && refusedWords().MatchString(head) {
			reason = "blocker_auth"
			return nil
		}
		if lane == Review {
			return nil
		}
		var success sql.NullInt64
		if err := q.QueryRowContext(ctx, `SELECT MAX(ended_at) FROM task_runs WHERE task_id = ? AND outcome = ? AND ended_at >= ?`, id,
			OutcomeCompleted, now.Add(-successWindow).Unix()).Scan(&success); err != nil {
			return err
		}
		if success.Valid {
			var requeued int
			if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_events WHERE task_id = ? AND kind IN (?, ?, ?, ?, ?, ?, ?, ?) AND created_at >= ?`,
				id, EventStatus, EventPromoted, EventPromotedManual, EventUnblocked, EventReclaimed, EventWoke, EventSpecified, EventDecomposed,
				success.Int64).Scan(&requeued); err != nil {
				return err
			}
			if requeued == 0 {
				reason = "recent_success"
				return nil
			}
		}
		var pulled sql.NullInt64
		rows, err := q.QueryContext(ctx, `SELECT created_at, body FROM task_comments WHERE task_id = ? AND created_at >= ?`, id,
			now.Add(-pullWindow).Unix())
		if err != nil {
			return err
		}
		linked := pullLink()
		for rows.Next() {
			var at int64
			var body string
			if err := rows.Scan(&at, &body); err != nil {
				rows.Close()
				return err
			}
			if linked.MatchString(body) && (!pulled.Valid || at > pulled.Int64) {
				pulled = sql.NullInt64{Int64: at, Valid: true}
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil || !pulled.Valid {
			return err
		}
		rows, err = q.QueryContext(ctx, `SELECT kind, payload FROM task_events WHERE task_id = ? AND kind IN (?, ?, ?) AND created_at > ?`, id,
			EventAssigned, EventChanges, EventReviewReopened, pulled.Int64)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var kind, text string
			if err := rows.Scan(&kind, &text); err != nil {
				return err
			}
			if handoff(kind, jsonMap(text)) {
				return nil
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		reason = "active_pr"
		return nil
	})
	return reason, err
}

// handoff reports whether an event indicates a manual or review handoff that clears active_pr suppression.
func handoff(kind string, payload map[string]any) bool {
	if kind != EventAssigned {
		return true
	}
	if payload["source"] == kanbanconfig.DefaultAssignee {
		return false
	}
	to, _ := payload["assignee"].(string)
	from, given := payload["from"]
	return to != "" && given && from != to
}

// Maximum recent ended runs inspected when counting protocol violations.
const violationScan = 50

// LastOutput delimits the trailing worker output appended to crash error messages.
const LastOutput = " Worker's last output: "

// Violations counts consecutive trailing protocol-violation runs, skipping rate-limited runs.
func (s *Store) Violations(ctx context.Context, id string) (int, error) {
	streak := 0
	err := s.read(ctx, func(q sqlitex.Querier) error {
		streak = 0
		rows, err := q.QueryContext(ctx, `SELECT outcome, error, metadata FROM task_runs WHERE task_id = ? AND ended_at IS NOT NULL `+
			`ORDER BY id DESC LIMIT ?`, id, violationScan)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var outcome, failure, metadata string
			if err := rows.Scan(&outcome, &failure, &metadata); err != nil {
				return err
			}
			if outcome == OutcomeRateLimited {
				continue
			}
			head, _, _ := strings.Cut(failure, LastOutput)
			marked, _ := jsonMap(metadata)["protocol_violation"].(bool)
			if outcome != OutcomeCrashed || !marked && !strings.Contains(head, "protocol violation") {
				break
			}
			streak++
		}
		return rows.Err()
	})
	return streak, err
}
