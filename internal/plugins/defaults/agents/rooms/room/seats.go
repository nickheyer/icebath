package room

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// A session a member answers in, in the store of the sessions of its profile
type Seat struct {
	Member  string
	Session string
	// When the member took the session up
	Seated time.Time
}

// Notes that the member answers in the session from now on, as its first reply made one or as the session it had was continued in
// another. A member keeps one session for a room, so each reply finds what the member did for the ones before. ErrInvalid for a session
// that answers for another member, ErrNoRoom for a room that is gone or disbanded
func (s *Store) Seat(ctx context.Context, room, member, session string) error {
	if err := exact(member, "id of a member"); err != nil {
		return err
	}
	if session == "" {
		return refuse(causeInvalid, "A member answers in a session.")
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
			return refuse(causeInvalid, "That session answers for another member of a room already.")
		}
		_, err = t.ExecContext(ctx, `UPDATE sessions SET seated_at = ? WHERE session = ?`, t.stamp(), session)
		return err
	})
}

// Where the member answers: the session it took up last, empty before its first reply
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

// Room and member the session answers for, which is how a tool or the prompt of a session knows the room it is in; false for a session
// of no room, or of a room that is gone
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

// Every session the members of the room answered in, the one taken up first first, which is what is ended as the room is disbanded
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
