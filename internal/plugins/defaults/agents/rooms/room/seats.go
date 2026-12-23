package room

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// Seat records a profile session assigned to a room member.
type Seat struct {
	Member  string
	Session string
	// Seated is when the member started using this session.
	Seated time.Time
}

// Seat records or refreshes the session binding for member in room so future turns resume the same session.
func (s *Store) Seat(ctx context.Context, room, member, session string) error {
	if err := exact(member, "member id"); err != nil {
		return err
	}
	if session == "" {
		return refuse(causeInvalid, "Session ID cannot be empty.")
	}
	return s.write(ctx, func(t *tx) error {
		found, err := wanted(ctx, t, room, false)
		if err != nil {
			return err
		}
		if err := found.seats(member); err != nil {
			return err
		}
		var owner, seated string
		err = t.QueryRowContext(ctx, `SELECT room_id, member_id FROM sessions WHERE session = ?`, session).Scan(&owner, &seated)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			_, err = t.ExecContext(ctx, `INSERT INTO sessions (session, room_id, member_id, seated_at) VALUES (?, ?, ?, ?)`, session, room,
				member, t.stamp())
			return err
		case err != nil:
			return err
		case owner != room || seated != member:
			return refuse(causeInvalid, "Session is already bound to another room member.")
		}
		_, err = t.ExecContext(ctx, `UPDATE sessions SET seated_at = ? WHERE session = ?`, t.stamp(), session)
		return err
	})
}

// Session returns the most recent session ID bound to member in room, or "" before the first reply.
func (s *Store) Session(ctx context.Context, room, member string) (string, error) {
	var session string
	err := s.read(ctx, func(q sqlitex.Querier) error {
		session = ""
		err := q.QueryRowContext(ctx, `SELECT session FROM sessions WHERE room_id = ? AND member_id = ? ORDER BY seated_at DESC, rowid DESC `+
			`LIMIT 1`, room, member).Scan(&session)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	return session, err
}

// Seated looks up the room ID and member ID bound to session, returning false if unbound.
func (s *Store) Seated(ctx context.Context, session string) (room, member string, ok bool, err error) {
	err = s.read(ctx, func(q sqlitex.Querier) error {
		room, member, ok = "", "", false
		err := q.QueryRowContext(ctx, `SELECT room_id, member_id FROM sessions WHERE session = ?`, session).Scan(&room, &member)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		ok = err == nil
		return err
	})
	if err != nil {
		return "", "", false, err
	}
	return room, member, ok, nil
}

// Sessions returns all session bindings for room ordered by seat timestamp so they can be closed on disband.
func (s *Store) Sessions(ctx context.Context, room string) ([]Seat, error) {
	var out []Seat
	err := s.read(ctx, func(q sqlitex.Querier) error {
		out = nil
		rows, err := q.QueryContext(ctx, `SELECT member_id, session, seated_at FROM sessions WHERE room_id = ? ORDER BY seated_at, rowid`, room)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var seat Seat
			var at int64
			if err := rows.Scan(&seat.Member, &seat.Session, &at); err != nil {
				return err
			}
			seat.Seated = time.UnixMilli(at)
			out = append(out, seat)
		}
		return rows.Err()
	})
	return out, err
}
