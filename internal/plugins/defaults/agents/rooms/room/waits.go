package room

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// StallAfter is the number of consecutive room preparation failures before stalling until user intervention.
	StallAfter = 3
)

// Ask represents a pending tool or permission approval requested by a running member reply task.
type Ask struct {
	Room   string
	Member string
	// Task and Generation identify the running task attempt.
	Task       string
	Generation int64
	// Session and Request identify the member session and approval prompt.
	Session string
	Request string
	// Command, Reason, and Title describe the requested action to whoever answers the prompt.
	Command string
	Reason  string
	Title   string
	// Choices lists valid response options.
	Choices []string
	// Asked is the creation timestamp, and Deadline is the expiration time (zero when no deadline is set).
	Asked    time.Time
	Deadline time.Time
	// Choice is the selected option once answered (empty while pending) at Answered.
	Choice   string
	Answered time.Time
}

const askColumns = "room_id, member_id, task_id, generation, session, request, command, reason, title, choices, asked_at, deadline, " +
	"choice, answered_at"

// scanAsk scans an approval row matching askColumns.
func scanAsk(row scanner) (Ask, error) {
	var ask Ask
	var choices string
	var asked int64
	var deadline, answered sql.NullInt64
	if err := row.Scan(&ask.Room, &ask.Member, &ask.Task, &ask.Generation, &ask.Session, &ask.Request, &ask.Command, &ask.Reason, &ask.Title,
		&choices, &asked, &deadline, &ask.Choice, &answered); err != nil {
		return Ask{}, err
	}
	if err := json.Unmarshal([]byte(choices), &ask.Choices); err != nil {
		return Ask{}, err
	}
	ask.Asked, ask.Deadline, ask.Answered = time.UnixMilli(asked), moment(deadline), moment(answered)
	return ask, nil
}

// unask removes pending approvals when their owning task is no longer running at that generation.
func (t *tx) unask(ctx context.Context, room string) error {
	_, err := t.ExecContext(ctx, `DELETE FROM asks WHERE room_id = ? AND NOT EXISTS (SELECT 1 FROM tasks WHERE tasks.room_id = asks.room_id `+
		`AND tasks.id = asks.task_id AND tasks.status = 'running' AND tasks.generation = asks.generation)`, room)
	return err
}

// Wait records or updates a pending approval for an active task attempt, preserving any existing answer for the same prompt.
func (s *Store) Wait(ctx context.Context, ask Ask) error {
	for _, field := range [][2]string{{ask.Room, "room id"}, {ask.Member, "member id"}, {ask.Task, "task id"}} {
		if err := exact(field[0], field[1]); err != nil {
			return err
		}
	}
	if ask.Generation < 1 || strings.TrimSpace(ask.Session) == "" || strings.TrimSpace(ask.Request) == "" || len(ask.Choices) == 0 {
		return refuse(causeInvalid, "Pending approvals require a valid attempt, session, request ID, and non-empty choices.")
	}
	choices, err := json.Marshal(ask.Choices)
	if err != nil {
		return err
	}
	return s.write(ctx, func(t *tx) error {
		if _, err := wanted(ctx, t, ask.Room, false); err != nil {
			return err
		}
		var runs bool
		if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM tasks WHERE room_id = ? AND id = ? AND status = 'running' AND `+
			`generation = ?)`, ask.Room, ask.Task, ask.Generation).Scan(&runs); err != nil {
			return err
		}
		if !runs {
			return ErrStaleTask
		}
		var deadline any
		if !ask.Deadline.IsZero() {
			deadline = ask.Deadline.UnixMilli()
		}
		_, err := t.ExecContext(ctx, `INSERT INTO asks (room_id, member_id, task_id, generation, session, request, command, reason, title, `+
			`choices, asked_at, deadline) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (room_id, member_id) DO UPDATE SET `+
			`task_id = excluded.task_id, generation = excluded.generation, session = excluded.session, request = excluded.request, `+
			`command = excluded.command, reason = excluded.reason, title = excluded.title, choices = excluded.choices, `+
			`asked_at = excluded.asked_at, deadline = excluded.deadline, choice = '', answered_at = NULL WHERE asks.task_id != `+
			`excluded.task_id OR asks.generation != excluded.generation OR asks.session != excluded.session OR asks.request != `+
			`excluded.request`, ask.Room, ask.Member, ask.Task, ask.Generation, ask.Session, ask.Request, ask.Command,
			ask.Reason, ask.Title, string(choices), t.stamp(), deadline)
		return err
	})
}

// Unwait deletes the approval matching ask's task, generation, and request ID without disturbing newer prompts.
func (s *Store) Unwait(ctx context.Context, ask Ask) error {
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `DELETE FROM asks WHERE room_id = ? AND member_id = ? AND task_id = ? AND generation = ? AND request = ?`,
			ask.Room, ask.Member, ask.Task, ask.Generation, ask.Request)
		return err
	})
}

// Waiting lists all pending and unconsumed answered approvals in room ordered by ask timestamp and member ID.
func (s *Store) Waiting(ctx context.Context, room string) ([]Ask, error) {
	room, err := ident(room, "room id")
	if err != nil {
		return nil, err
	}
	var out []Ask
	err = s.read(ctx, func(q sqlitex.Querier) error {
		out = nil
		rows, err := q.QueryContext(ctx, `SELECT `+askColumns+` FROM asks WHERE room_id = ? ORDER BY asked_at, member_id`, room)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			ask, err := scanAsk(rows)
			if err != nil {
				return err
			}
			out = append(out, ask)
		}
		return rows.Err()
	})
	return out, err
}

// Answer submits choice for the active approval matching task, generation, and request, returning the updated Ask.
// Retrying with the same choice is idempotent, while conflicting answers or stale prompts return ErrNoAsk.
func (s *Store) Answer(ctx context.Context, room, member, task string, generation int64, request, choice string) (Ask, error) {
	var answered Ask
	err := s.write(ctx, func(t *tx) error {
		answered = Ask{}
		ask, err := scanAsk(t.QueryRowContext(ctx, `SELECT `+askColumns+` FROM asks WHERE room_id = ? AND member_id = ?`, room, member))
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrNoAsk
		case err != nil:
			return err
		case ask.Task != task || ask.Generation != generation || ask.Request != request:
			return ErrNoAsk
		case !slices.Contains(ask.Choices, choice):
			return refuse(causeInvalid, "Approval choice must be one of %s.", strs.Or(ask.Choices))
		case ask.Choice == choice:
			answered = ask
			return nil
		case ask.Choice != "":
			return ErrNoAsk
		}
		if _, err := t.ExecContext(ctx, `UPDATE asks SET choice = ?, answered_at = ? WHERE room_id = ? AND member_id = ? AND choice = ''`,
			choice, t.stamp(), room, member); err != nil {
			return err
		}
		ask.Choice, ask.Answered = choice, time.UnixMilli(t.stamp())
		answered = ask
		return nil
	})
	if err != nil {
		return Ask{}, err
	}
	return answered, nil
}

// Stall tracks repeated room preparation failures.
type Stall struct {
	// Failures counts consecutive failures.
	Failures int
	// Stalled halts automatic room preparation until a user action retries or advances the room.
	Stalled bool
	// Error records the most recent failure summary.
	Error string
	At    time.Time
}

// Stalled returns the current stall state for room (zero value when healthy).
func (s *Store) Stalled(ctx context.Context, room string) (Stall, error) {
	var stall Stall
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var at int64
		stall = Stall{}
		err := q.QueryRowContext(ctx, `SELECT failures, stalled, error, updated_at FROM stalls WHERE room_id = ?`, room).Scan(&stall.Failures,
			&stall.Stalled, &stall.Error, &at)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		stall.At = time.UnixMilli(at)
		return err
	})
	return stall, err
}

// Failed records a room preparation failure, returning true when this failure transitions the room into stalled state.
func (s *Store) Failed(ctx context.Context, room, why string, counts bool) (bool, error) {
	var stalls bool
	err := s.write(ctx, func(t *tx) error {
		stalls = false
		if _, err := wanted(ctx, t, room, false); err != nil {
			return err
		}
		var failures int
		var stalled bool
		err := t.QueryRowContext(ctx, `SELECT failures, stalled FROM stalls WHERE room_id = ?`, room).Scan(&failures, &stalled)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if counts && !stalled {
			failures++
			stalls = failures >= StallAfter
		}
		return t.stall(ctx, room, failures, stalled || stalls, why)
	})
	return stalls, err
}

// Stall immediately marks room stalled after a failed user-triggered retry.
func (s *Store) Stall(ctx context.Context, room, why string) error {
	return s.write(ctx, func(t *tx) error {
		if _, err := wanted(ctx, t, room, false); err != nil {
			return err
		}
		return t.stall(ctx, room, StallAfter, true, why)
	})
}

// stall inserts or updates the stall row for room.
func (t *tx) stall(ctx context.Context, room string, failures int, stalled bool, why string) error {
	_, err := t.ExecContext(ctx, `INSERT INTO stalls (room_id, failures, stalled, error, updated_at) VALUES (?, ?, ?, ?, ?) ON CONFLICT `+
		`(room_id) DO UPDATE SET failures = excluded.failures, stalled = excluded.stalled, error = excluded.error, updated_at = `+
		`excluded.updated_at`, room, failures, flag(stalled), strs.Line(why), t.stamp())
	return err
}

// Unstall clears recorded preparation failures for room.
func (s *Store) Unstall(ctx context.Context, room string) error {
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `DELETE FROM stalls WHERE room_id = ?`, room)
		return err
	})
}
