package room

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Failures of the preparation of a room in a row after which the room is left alone until the person has it tried again
	StallAfter = 3
	// Most characters kept of why the preparation of a room failed, and of what an approval would run
	maxWhy = 300
)

// An approval the reply of a member waits on, kept in the store so every icebath shows it and any of them answers it: the one that
// runs the reply reads the answer and gives it to the session that asked
type Ask struct {
	Room   string
	Member string
	// Task and try the reply that asked is
	Task       string
	Generation int64
	// Session of the member the prompt waits in, and the id the prompt is answered by there
	Session string
	Request string
	// What would run or change, what it was flagged as, and the heading of a prompt that is no approval of a command
	Command string
	Reason  string
	Title   string
	// Answers it takes
	Choices []string
	// When it was asked, and when it stops waiting, zero for never
	Asked    time.Time
	Deadline time.Time
	// Answer given, empty while it waits, and when
	Choice   string
	Answered time.Time
}

const askColumns = "room_id, member_id, task_id, generation, session, request, command, reason, title, choices, asked_at, deadline, " +
	"choice, answered_at"

// The approval a row holds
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

// Lets go of every approval of the room whose reply no longer runs as the try that asked, so none is shown, or answered, once its reply
// ended, was stopped or was lost
func (t *tx) unask(ctx context.Context, room string) error {
	_, err := t.ExecContext(ctx, `DELETE FROM asks WHERE room_id = ? AND NOT EXISTS (SELECT 1 FROM tasks WHERE tasks.room_id = asks.room_id `+
		`AND tasks.id = asks.task_id AND tasks.status = 'running' AND tasks.generation = asks.generation)`, room)
	return err
}

// Notes that the reply of the member waits on the approval, in place of what it waited on before. The same prompt noted again keeps the
// answer it was given. ErrStaleTask when the task no longer runs as the try that asks, ErrNoRoom for a room that is gone or disbanded
func (s *Store) Wait(ctx context.Context, ask Ask) error {
	for _, field := range [][2]string{{ask.Room, "id of a room"}, {ask.Member, "id of a member"}, {ask.Task, "id of a task"}} {
		if err := exact(field[0], field[1]); err != nil {
			return err
		}
	}
	if ask.Generation < 1 || strings.TrimSpace(ask.Session) == "" || strings.TrimSpace(ask.Request) == "" || len(ask.Choices) == 0 {
		return refuse(causeInvalid, "An approval that waits names the try that asked, its session, its prompt and the answers it takes.")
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
			`excluded.request`, ask.Room, ask.Member, ask.Task, ask.Generation, ask.Session, ask.Request, strs.Clip(ask.Command, maxWhy),
			strs.Clip(ask.Reason, maxWhy), strs.Clip(ask.Title, maxWhy), string(choices), t.stamp(), deadline)
		return err
	})
}

// Lets go of the approval, answered or not, as the try that asked took its answer up or stopped asking, while it is still the prompt
// of that try that the reply of the member waits on: what a later try of the member waits on is left alone, so an icebath that fell
// behind takes nothing away from the one that runs the room by now
func (s *Store) Unwait(ctx context.Context, ask Ask) error {
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `DELETE FROM asks WHERE room_id = ? AND member_id = ? AND task_id = ? AND generation = ? AND request = ?`,
			ask.Room, ask.Member, ask.Task, ask.Generation, ask.Request)
		return err
	})
}

// Approvals the replies of the room wait on, the one asked first first, those answered and not yet given to their session too
func (s *Store) Waiting(ctx context.Context, room string) ([]Ask, error) {
	room, err := ident(room, "id of a room")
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

// Answers the approval the reply of the member waits on, as long as it is still the prompt of that try; the approval as answered,
// which the icebath that runs the reply gives to its session. Answering it the same way again changes nothing. ErrNoAsk when the reply
// waits on nothing, on another prompt, or was answered another way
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
			return refuse(causeInvalid, "That approval is answered with %s.", strs.Or(ask.Choices))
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

// How the preparation of a room stands: what the policy does each time the room is looked at, its outcomes written and its next reply
// queued
type Stall struct {
	// Failures in a row
	Failures int
	// The room is left alone until the person sends a message, lets a discussion go on or has the preparation tried again
	Stalled bool
	// Why it failed last
	Error string
	At    time.Time
}

// How the preparation of the room stands, the zero value for one that never failed since it last went well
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

// Notes that the preparation of the room failed and why. A failure that counts, one no later try mends by itself, stalls the room once
// StallAfter of them came in a row: true exactly for the failure that does, so the room is told once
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

// Stalls the room at once, as a try the person asked for failed
func (s *Store) Stall(ctx context.Context, room, why string) error {
	return s.write(ctx, func(t *tx) error {
		if _, err := wanted(ctx, t, room, false); err != nil {
			return err
		}
		return t.stall(ctx, room, StallAfter, true, why)
	})
}

// Writes how the preparation of the room stands
func (t *tx) stall(ctx context.Context, room string, failures int, stalled bool, why string) error {
	_, err := t.ExecContext(ctx, `INSERT INTO stalls (room_id, failures, stalled, error, updated_at) VALUES (?, ?, ?, ?, ?) ON CONFLICT `+
		`(room_id) DO UPDATE SET failures = excluded.failures, stalled = excluded.stalled, error = excluded.error, updated_at = `+
		`excluded.updated_at`, room, failures, flag(stalled), strs.Clip(strs.Line(why), maxWhy), t.stamp())
	return err
}

// Forgets the failures of the preparation of the room, as it went well or the person asked for it to be tried again
func (s *Store) Unstall(ctx context.Context, room string) error {
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `DELETE FROM stalls WHERE room_id = ?`, room)
		return err
	})
}
