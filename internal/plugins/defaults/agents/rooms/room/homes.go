package room

import (
	"context"
	"database/sql"
	"errors"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// maxHome caps the bytes in a member home
const maxHome = 4 << 10

// GuardSubmit and GuardExecute are the member check operations that need the task running. Every other operation also accepts a task
// that is stopping
const (
	GuardSubmit  = "submit"
	GuardExecute = "execute"
)

// Guard is the member check that Authorized runs inside one read: the room and its stored owner, the room host and epoch that the
// caller knows, and the member with the local profile that answers for the member
type Guard struct {
	Room, Owner string
	Authority   string
	Epoch       int64
	Member      string
	Profile     string
	// Current is the caller's answer, read before the check, for whether the member home still matches the home that reached the member
	Current bool
	// Task is the reply the check is about, with its try in Generation. A nil Task checks the member only
	Task       *Identity
	Generation int64
}

// checkHome refuses an empty or oversized member home
func checkHome(home string) error {
	if home == "" || len(home) > maxHome || !utf8.ValidString(home) {
		return refuse(causeInvalid, "A member home is text of up to %d bytes.", maxHome)
	}
	return nil
}

// RecordHome adds the home to the homes recorded for the member in the room, after those recorded before, unless the home is already
// there. Disband forgets the room homes
func (s *Store) RecordHome(ctx context.Context, room, member, home string) error {
	room, err := ident(room, "room id")
	if err != nil {
		return err
	}
	if member, err = ident(member, "member id"); err != nil {
		return err
	}
	if err := checkHome(home); err != nil {
		return err
	}
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO homes (room_id, member_id, home, ordinal) SELECT ?, ?, ?, COALESCE(MAX(ordinal), `+
			`0) + 1 FROM homes WHERE room_id = ? AND member_id = ?`, room, member, home, room, member)
		return err
	})
}

// Homes returns the homes recorded for the member in the room, in the order they were first recorded
func (s *Store) Homes(ctx context.Context, room, member string) ([]string, error) {
	var out []string
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		out, err = texts(ctx, q, `SELECT home FROM homes WHERE room_id = ? AND member_id = ? ORDER BY ordinal`, room, member)
		return err
	})
	return out, err
}

// RecordAttemptHome records, in one write, the home that admitted one try at a member task. It first drops the member's attempt homes
// for tries that are over: the task row is gone, the task moved to another try, or the task left the running, stopping, deferred and
// indeterminate states. The attempt being recorded stays, and the first home recorded for a try wins. Disband forgets the attempt
// homes with the room homes
func (s *Store) RecordAttemptHome(ctx context.Context, room, member, task string, generation int64, home string) error {
	room, err := ident(room, "room id")
	if err != nil {
		return err
	}
	if member, err = ident(member, "member id"); err != nil {
		return err
	}
	if task, err = ident(task, "task id"); err != nil {
		return err
	}
	if generation < 1 {
		return refuse(causeInvalid, "A try at a reply is counted from 1.")
	}
	if err := checkHome(home); err != nil {
		return err
	}
	return s.write(ctx, func(t *tx) error {
		if _, err := t.ExecContext(ctx, `DELETE FROM attempt_homes WHERE room_id = ? AND member_id = ? AND NOT (task_id = ? AND `+
			`generation = ?) AND NOT EXISTS (SELECT 1 FROM tasks WHERE tasks.room_id = attempt_homes.room_id AND tasks.id = `+
			`attempt_homes.task_id AND tasks.generation = attempt_homes.generation AND tasks.status IN ('running', 'stopping', 'deferred', `+
			`'indeterminate'))`, room, member, task, generation); err != nil {
			return err
		}
		_, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO attempt_homes (room_id, member_id, task_id, generation, home) VALUES `+
			`(?, ?, ?, ?, ?)`, room, member, task, generation, home)
		return err
	})
}

// AttemptHome returns the home recorded for one try at a member task, regardless of the task state, and false when no home was recorded
// for the try
func (s *Store) AttemptHome(ctx context.Context, room, member, task string, generation int64) (string, bool, error) {
	var home string
	var ok bool
	err := s.read(ctx, func(q sqlitex.Querier) error {
		home, ok = "", false
		err := q.QueryRowContext(ctx, `SELECT home FROM attempt_homes WHERE room_id = ? AND member_id = ? AND task_id = ? AND `+
			`generation = ?`, room, member, task, generation).Scan(&home)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		ok = err == nil
		return err
	})
	if err != nil {
		return "", false, err
	}
	return home, ok, nil
}

// StoppingHomes returns, from one read, the homes recorded for member tries that are still the current try at a stopping or deferred
// task, each home once. Each of those homes may still answer for the stop it was asked
func (s *Store) StoppingHomes(ctx context.Context, room, member string) ([]string, error) {
	var out []string
	err := s.read(ctx, func(q sqlitex.Querier) error {
		out = nil
		homes, err := texts(ctx, q, `SELECT a.home FROM attempt_homes a JOIN tasks t ON t.room_id = a.room_id AND t.id = a.task_id AND `+
			`t.generation = a.generation WHERE a.room_id = ? AND a.member_id = ? AND t.status IN ('stopping', 'deferred') ORDER BY a.task_id, `+
			`a.generation`, room, member)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, home := range homes {
			if !seen[home] {
				seen[home] = true
				out = append(out, home)
			}
		}
		return nil
	})
	return out, err
}

// Authorized runs the member check as one read behind the epoch fence. The stored room owner must equal the guard owner, the room must
// be live and hosted at the guard host and epoch, the member must sit in the room as a local member with the guard profile, and the
// member home must still be current. With a task, the task row must be the guarded task at the guarded try, answered by the guarded
// member, and running, or stopping for operations other than GuardSubmit and GuardExecute. It returns false at the first check that
// fails, and refuses ErrAuthority when the fence refuses. The check is authorized, the one MemberGuard runs inside its rooms write
func (s *Store) Authorized(ctx context.Context, guard Guard, epoch int64, operation string) (bool, error) {
	var ok bool
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		ok, err = authorized(ctx, q, s.self(), guard, epoch, operation)
		return err
	})
	if err != nil {
		return false, err
	}
	return ok, nil
}
