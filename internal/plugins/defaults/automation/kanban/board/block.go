package board

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/hooks"
)

// Blocks in a row of one kind after which a task goes to triage for a person rather than waiting in blocked again
const loopLimit = 2

// What a dependency block is told when no parent of the task is open, so it was recorded as needs_input
const rekinded = `kind="dependency" only waits on an incomplete parent; no parent is open, so this was recorded as needs_input (sticky ` +
	`until a human unblocks) instead of parking in todo where the dispatcher would respawn it.`

// A block a worker or a user asks: the run it closes, zero for a caller that holds none; why, and the kind of wait
type Blocking struct {
	Run          int64
	Reason, Kind string
	Actor        string
}

// Stops work on a ready or running task and routes it by why: a dependency waits in todo while a parent is open and is recorded as
// needs_input when none is. A block of the kind of the one before goes to triage. Any other waits in blocked. Each of them tells the
// hooks of the blocked task. A blocked task with no kind is given the kind in place
func (s *Store) Block(ctx context.Context, id string, block Blocking) (Landed, error) {
	wanted, reason := strings.TrimSpace(block.Kind), strings.TrimSpace(block.Reason)
	if wanted != "" && wanted != Dependency && wanted != NeedsInput && wanted != Capability && wanted != Transient {
		return Landed{}, fmt.Errorf("A block kind is dependency, needs_input, capability or transient, not %s.", wanted)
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
				return moved(task, 0, "be given a kind of block")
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

// A park a worker or a user asks: the run it closes, zero for a caller that holds none; why, and when the task wakes on its own, zero for
// an unblock alone
type Scheduling struct {
	Run    int64
	Reason string
	Until  time.Time
	Actor  string
}

// Parks a todo, ready, running or blocked task in scheduled until its time comes, or until an unblock when it names none. The column it
// was taken from, review for a review, is kept for its return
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

// Sends a blocked or scheduled task back to work, its failures forgotten: to todo while a parent is open, otherwise to where it goes back
// to, review for a review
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
		if _, err := t.end(task.Run, OutcomeReclaimed, "Closed as the task was unblocked while this run was still open.", "", nil); err != nil {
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

// Moves a todo or blocked task to ready by hand once its parents are done. A dry run only checks that it may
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
			return &Refusal{Kind: RefusedState, Message: fmt.Sprintf("the task %s is %s, and only a todo or blocked task is promoted", id,
				task.Status)}
		}
		open, err := t.open(id)
		if err != nil {
			return err
		}
		if len(open) > 0 {
			return waiting(id, open)
		}
		landed = Landed{Task: id, Status: Ready}
		if dry {
			return nil
		}
		result, err := t.Exec(`UPDATE tasks SET status = ? WHERE id = ? AND status = ?`, Ready, id, task.Status)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return moved(task, 0, "be promoted")
		}
		return t.event(id, 0, EventPromotedManual, map[string]any{"actor": actor, "reason": reason})
	})
	return landed, err
}

// Wakes the scheduled tasks whose time came, each back to the column it was taken from, to todo while a parent is open. How many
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

// Column a ready or running task goes back to once let go of: the lane of its open run, otherwise ready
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

// Closes the open run of the task with the outcome and why, or records a run that closed now when it has none and there is a why to keep;
// the run, zero for none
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
