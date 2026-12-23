package room

import (
	"context"
	"database/sql"
	"errors"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// maxHome caps the byte length of a member home identifier.
const maxHome = 4 << 10

// Guard operation names; GuardSubmit and GuardExecute require the task to be running, while others also permit stopping.
const (
	GuardSubmit  = "submit"
	GuardExecute = "execute"
)

// Guard specifies the room, owner, authority, member, and optional task attempt validated atomically by Authorized.
type Guard struct {
	Room, Owner string
	Authority   string
	Epoch       int64
	Member      string
	Profile     string
	// Current reports whether the caller verified that the member's home still matches its recorded home.
	Current bool
	// Task and Generation scope validation to a specific active task attempt (nil checks member membership only).
	Task       *Identity
	Generation int64
}

// checkHome validates that home is non-empty UTF-8 within maxHome bytes.
func checkHome(home string) error {
	if home == "" || len(home) > maxHome || !utf8.ValidString(home) {
		return refuse(causeInvalid, "Member home must be non-empty UTF-8 up to %d bytes.", maxHome)
	}
	return nil
}

// RecordHome appends home to the ordered list of homes recorded for member in room if not already present.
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

// Homes returns the recorded homes for member in room in insertion order.
func (s *Store) Homes(ctx context.Context, room, member string) ([]string, error) {
	var out []string
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		out, err = texts(ctx, q, `SELECT home FROM homes WHERE room_id = ? AND member_id = ? ORDER BY ordinal`, room, member)
		return err
	})
	return out, err
}

// RecordAttemptHome records the home associated with a specific task attempt after pruning inactive attempt entries.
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
		return refuse(causeInvalid, "Attempt generation must start at 1.")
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

// AttemptHome looks up the home recorded for a task attempt, returning false if none was recorded.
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

// StoppingHomes returns deduplicated homes for member's active attempts currently in stopping or deferred state.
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

// Authorized checks guard atomically within a read transaction behind an epoch fence, returning ErrAuthority on fence mismatch.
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
