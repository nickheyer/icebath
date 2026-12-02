package board

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/hooks"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What an attempt came to, as the dispatcher settles a run nothing else closed
type Ending struct {
	Run     int64
	Outcome string
	// Words of what happened, kept as the run's error and the task's last failure
	Error string
	// The failure counts toward the limit; a trip blocks the task at once and for good until a person unblocks it
	Counts, Trip bool
	// The failure came from icebath rather than the worker, never counted
	Infrastructure bool
	// Failures in a row after which a task naming none is blocked
	Limit    int
	Metadata map[string]any
	// Fields the event of the outcome carries besides error, failures and retry_status
	Detail map[string]any
}

// How settling left the task
type Settled struct {
	Status   string
	Failures int
	GaveUp   bool
}

// Outcomes that never count toward the limit: icebath stopped, a person stopped it, it made no progress, or the provider limited requests
var uncounted = []string{OutcomeInterrupted, OutcomeReclaimed, OutcomeStale, OutcomeRateLimited}

// Most characters of an ending's words kept
const failureWords = 500

// Settles the task's open run, which no outcome closed yet, as the breaker counts failures: back to the column it was claimed from, to
// todo while a parent is open, or blocked for a person once its failures in a row reach its limit or the ending trips, a trip for good
// until a person unblocks it. An ending with no words keeps the last failure the task had
func (s *Store) Settle(ctx context.Context, id string, ending Ending) (Settled, error) {
	failure := strs.Head(strings.TrimSpace(ending.Error), failureWords)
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
		retry := retryStatus(t, run)
		counts := ending.Counts && !ending.Infrastructure && !slices.Contains(uncounted, ending.Outcome)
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
			// A parent reopened or linked while the run went on holds the task in todo, from where it moves on once the parent is done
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

// Column a task goes back to when the run is let go of: review for a run claimed from review, else ready; for no run, where the task's
// newest event says it goes back to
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

// Words of a last failure that tell of a credential, a quota or an access the provider refused, which starting again would only repeat
var refusedWords = regexp.MustCompile(`(?i)\b(quota|rate[\s_\-]?limit|429|403|auth|authenticat(?:e|es|ed|ing|ion)|` +
	`authoriz(?:e|es|ed|ing|ation)|authoris(?:e|es|ed|ing|ation)|authz|unauthorized|forbidden|billing|subscription|access[\s_]denied|` +
	`permission[\s_]denied|invalid[\s_]api[\s_]key)\b`)

// Address of a GitHub pull request in a comment
var pullLink = regexp.MustCompile(`(?i)https?://github\.com/[^/\s]+/[^/\s]+/pull/\d+`)

// How long a recent success, and a comment naming an open pull request, keep a ready task from starting again
const (
	successWindow = time.Hour
	pullWindow    = 24 * time.Hour
)

// Why a ready or review task should not start now: a cooldown, a recent success or an open pull request; empty when it may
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
		// What the worker last wrote, kept after the words of a crash, tells nothing of what the provider refused
		head, _, _ := strings.Cut(failure, LastOutput)
		if head != "" && outcome != OutcomeCrashed && refusedWords.MatchString(head) {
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
			if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_events WHERE task_id = ? AND kind IN (?, ?, ?, ?) AND created_at >= ?`,
				id, EventStatus, EventPromoted, EventUnblocked, EventReclaimed, success.Int64).Scan(&requeued); err != nil {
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
		for rows.Next() {
			var at int64
			var body string
			if err := rows.Scan(&at, &body); err != nil {
				rows.Close()
				return err
			}
			if pullLink.MatchString(body) && (!pulled.Valid || at > pulled.Int64) {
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

// Whether an event handed the task on: changes asked, a review reopened, or an assignment from one profile to another that the default
// profile setting did not make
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

// Most of the newest ended runs of a task a count of protocol violations looks at
const violationScan = 50

// Where the words of the worker's last reply begin in the error of a run that ended without a handoff, which the dispatcher writes the
// words of a crash with and the guards read them by
const LastOutput = " Worker's last output: "

// Trailing runs of the task that ended clean with no handoff, rate limited runs skipped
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
