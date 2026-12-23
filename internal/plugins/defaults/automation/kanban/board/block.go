package board

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/hooks"
)

// Consecutive blocks of the same kind before routing the task to triage.
const loopLimit = 2

// Note added when a dependency block has zero open parents and falls back to needs_input.
const rekinded = `kind="dependency" only waits on an incomplete parent. No parent is open, so this was recorded as needs_input (sticky ` +
	`until a human unblocks) instead of parking in todo where the dispatcher would respawn it.`

// Blocking describes a request to block a task and optionally close an active run.
type Blocking struct {
	Run          int64
	Reason, Kind string
	Actor        string
}

// Block pauses a task and routes it to todo (dependency), triage (block loop), or blocked.
func (s *Store) Block(ctx context.Context, id string, block Blocking) (Landed, error) {
	wanted, reason := strings.TrimSpace(block.Kind), strings.TrimSpace(block.Reason)
	if wanted != "" && wanted != Dependency && wanted != NeedsInput && wanted != Capability && wanted != Transient {
		return Landed{}, fmt.Errorf("Block kind %s is not one of dependency, needs_input, capability, or transient.", wanted)
	}
	var landed Landed
	err := s.write(ctx, func(t *tx) error {
		landed = Landed{}
		kind := wanted
		task, err := t.task(id)
		if err != nil {
			return err
		}
		if task.Status == Blocked && kind != "" && block.Run == 0 && task.BlockKind == "" && task.Run == 0 {
			result, err := t.Exec(`UPDATE tasks SET block_kind = ?, block_recurrences = 1 WHERE id = ? AND status = ? AND block_kind = '' `+
				`AND current_run IS NULL`, kind, id, Blocked)
			if err != nil {
				return err
			}
			if n, _ := result.RowsAffected(); n == 0 {
				return moved(task, 0, "update block kind")
			}
			if err := t.event(id, 0, EventBlocked, map[string]any{"kind": kind, "reason": reason, "classified_in_place": true,
				"actor": block.Actor}); err != nil {
				return err
			}
			landed = Landed{Task: id, Status: Blocked, Kind: kind}
			return nil
		}
		if task.Status != Ready && task.Status != Running || block.Run != 0 && task.Run != block.Run {
			return moved(task, block.Run, "be blocked")
		}
		if err := s.busy(task, block.Run, false); err != nil {
			return err
		}
		from, err := t.lane(task)
		if err != nil {
			return err
		}
		asked, note := "", ""
		if kind == Dependency {
			open, err := t.open(id)
			if err != nil {
				return err
			}
			if len(open) == 0 {
				kind, asked, note = NeedsInput, Dependency, rekinded
			}
		}
		status, event, outcome, recurrences := Todo, EventDependency, OutcomeDependency, task.BlockRecurrences
		payload := map[string]any{"reason": reason, "kind": kind, "source_status": from, "actor": block.Actor}
		if kind != Dependency {
			status, event, outcome, recurrences = Blocked, EventBlocked, OutcomeBlocked, 1
			if task.BlockKind == kind {
				recurrences = task.BlockRecurrences + 1
			}
			payload["recurrences"] = recurrences
			if recurrences >= loopLimit {
				status, event = Triage, EventBlockLoop
				payload["limit"] = loopLimit
			}
		}
		if asked != "" {
			payload["requested_kind"], payload["rekind_reason"] = asked, "no_open_parent"
		}
		result, err := t.Exec(`UPDATE tasks SET status = ?, claim = '', current_run = NULL, block_kind = ?, block_recurrences = ? `+
			`WHERE id = ? AND status = ? AND current_run IS ?`, status, kind, recurrences, id, task.Status, orNull(task.Run))
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return moved(task, block.Run, "be blocked")
		}
		closed, err := t.finish(task, from, outcome, reason)
		if err != nil {
			return err
		}
		if err := t.event(id, closed, event, payload); err != nil {
			return err
		}
		t.fire(task.Assignee, id, hooks.BoardTaskBlocked{Board: t.about(task), Assignee: task.Assignee, Run: closed, Reason: reason,
			DataUse: hooks.TurnOf(ctx).DataUse})
		landed = Landed{Task: id, Run: closed, Status: status, Kind: kind, Asked: asked, Note: note}
		return nil
	})
	return landed, err
}

// Scheduling describes a request to defer a task until a wake time or manual unblock.
type Scheduling struct {
	Run    int64
	Reason string
	Until  time.Time
	Actor  string
}

// Schedule moves a task to scheduled until Until or a manual unblock.
func (s *Store) Schedule(ctx context.Context, id string, schedule Scheduling) (Landed, error) {
	reason := strings.TrimSpace(schedule.Reason)
	var landed Landed
	err := s.write(ctx, func(t *tx) error {
		landed = Landed{}
		task, err := t.task(id)
		if err != nil {
			return err
		}
		if task.Status != Todo && task.Status != Ready && task.Status != Running && task.Status != Blocked ||
			schedule.Run != 0 && task.Run != schedule.Run {
			return moved(task, schedule.Run, "be scheduled")
		}
		if err := s.busy(task, schedule.Run, false); err != nil {
			return err
		}
		from := Ready
		switch task.Status {
		case Running:
			from, err = t.lane(task)
		case Todo, Blocked:
			from, err = t.resume(id)
		}
		if err != nil {
			return err
		}
		result, err := t.Exec(`UPDATE tasks SET status = ?, claim = '', current_run = NULL, scheduled_until = ? WHERE id = ? AND status = ? `+
			`AND current_run IS ?`, Scheduled, epoch(schedule.Until), id, task.Status, orNull(task.Run))
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return moved(task, schedule.Run, "be scheduled")
		}
		closed, err := t.finish(task, from, OutcomeScheduled, reason)
		if err != nil {
			return err
		}
		payload := map[string]any{"reason": reason, "source_status": from, "actor": schedule.Actor}
		if !schedule.Until.IsZero() {
			payload["until"] = schedule.Until.Unix()
		}
		if err := t.event(id, closed, EventScheduled, payload); err != nil {
			return err
		}
		landed = Landed{Task: id, Run: closed, Status: Scheduled}
		return nil
	})
	return landed, err
}

// Unblock resets failure counters and returns a blocked or scheduled task to todo or its resume lane.
func (s *Store) Unblock(ctx context.Context, id, reason, actor string) (Landed, error) {
	reason = strings.TrimSpace(reason)
	var landed Landed
	err := s.write(ctx, func(t *tx) error {
		landed = Landed{}
		task, err := t.task(id)
		if err != nil {
			return err
		}
		if task.Status != Blocked && task.Status != Scheduled {
			return moved(task, 0, "be unblocked")
		}
		resume, err := t.resume(id)
		if err != nil {
			return err
		}
		if _, err := t.end(task.Run, OutcomeReclaimed, "Closed because the task was unblocked while this run was open.", "", nil); err != nil {
			return err
		}
		open, err := t.open(id)
		if err != nil {
			return err
		}
		to := resume
		if len(open) > 0 {
			to = Todo
		}
		result, err := t.Exec(`UPDATE tasks SET status = ?, claim = '', current_run = NULL, failures = 0, last_failure = '', `+
			`scheduled_until = NULL WHERE id = ? AND status = ?`, to, id, task.Status)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return moved(task, 0, "be unblocked")
		}
		payload := map[string]any{"status": to, "resume_status": resume, "actor": actor}
		if reason != "" {
			payload["reason"] = reason
		}
		if err := t.event(id, 0, EventUnblocked, payload); err != nil {
			return err
		}
		landed = Landed{Task: id, Status: to}
		return nil
	})
	return landed, err
}

// Promote manually moves a todo or blocked task to its resume lane once parents finish. With dry it only validates.
func (s *Store) Promote(ctx context.Context, id, reason, actor string, dry bool) (Landed, error) {
	reason = strings.TrimSpace(reason)
	var landed Landed
	err := s.write(ctx, func(t *tx) error {
		landed = Landed{}
		task, err := t.task(id)
		if err != nil {
			return err
		}
		if task.Status != Todo && task.Status != Blocked {
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("task %s is %s, and only todo or blocked tasks can be promoted", id,
				task.Status)}
		}
		open, err := t.open(id)
		if err != nil {
			return err
		}
		if len(open) > 0 {
			return waiting(id, open)
		}
		resume, err := t.resume(id)
		if err != nil {
			return err
		}
		landed = Landed{Task: id, Status: resume}
		if dry {
			return nil
		}
		if _, err := t.end(task.Run, OutcomeReclaimed, "Closed because the task was manually promoted while this run was open.", "", nil); err != nil {
			return err
		}
		result, err := t.Exec(`UPDATE tasks SET status = ?, claim = '', current_run = NULL, failures = 0, last_failure = '' `+
			`WHERE id = ? AND status = ?`, resume, id, task.Status)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return moved(task, 0, "be promoted")
		}
		payload := map[string]any{"actor": actor, "reason": reason}
		if resume != Ready {
			payload["status"] = resume
		}
		return t.event(id, 0, EventPromotedManual, payload)
	})
	return landed, err
}

// Wake transitions scheduled tasks past their wake time back to todo or their resume lane.
func (s *Store) Wake(ctx context.Context) (int, error) {
	woke := 0
	err := s.write(ctx, func(t *tx) error {
		woke = 0
		rows, err := t.Query(`SELECT id, scheduled_until FROM tasks WHERE status = ? AND scheduled_until IS NOT NULL AND scheduled_until <= ? `+
			`ORDER BY scheduled_until, id`, Scheduled, t.now.Unix())
		if err != nil {
			return err
		}
		type due struct {
			id    string
			until int64
		}
		var tasks []due
		for rows.Next() {
			var d due
			if err := rows.Scan(&d.id, &d.until); err != nil {
				rows.Close()
				return err
			}
			tasks = append(tasks, d)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, d := range tasks {
			open, err := t.open(d.id)
			if err != nil {
				return err
			}
			to, err := t.resume(d.id)
			if err != nil {
				return err
			}
			if len(open) > 0 {
				to = Todo
			}
			result, err := t.Exec(`UPDATE tasks SET status = ?, scheduled_until = NULL WHERE id = ? AND status = ?`, to, d.id, Scheduled)
			if err != nil {
				return err
			}
			if n, _ := result.RowsAffected(); n == 0 {
				continue
			}
			if err := t.event(d.id, 0, EventWoke, map[string]any{"until": d.until, "status": to}); err != nil {
				return err
			}
			woke++
		}
		return nil
	})
	return woke, err
}

// lane returns the resume column for a task (the open run's lane, or ready).
func (t *tx) lane(task Task) (string, error) {
	if task.Status != Running || task.Run == 0 {
		return Ready, nil
	}
	run, err := t.run(task.Run)
	if err != nil {
		return "", err
	}
	return retryStatus(t, run), nil
}

// finish closes an open run with outcome and summary, or records a synthetic run if summary is non-empty.
func (t *tx) finish(task Task, lane, outcome, summary string) (int64, error) {
	ended, err := t.end(task.Run, outcome, summary, "", nil)
	if err != nil || ended {
		return task.Run, err
	}
	if summary == "" {
		return 0, nil
	}
	return t.synthesize(task, lane, outcome, summary, nil)
}
