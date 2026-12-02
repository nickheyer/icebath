package room

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// How long a lease of a room lasts once taken or renewed. The icebath that holds it renews it at half that, and another takes the
// room over once it ran out
const LeaseTTL = 30 * time.Second

// A room as the icebath that hosts it names it: every write fenced on it is refused once the room changed hands
type Binding struct {
	Room string
	// Icebath that hosts the room, and how often the room changed hands, from 1
	Authority string
	Epoch     int64
}

// The lease of a room: the one run of icebath that runs its replies for now, so no two ever run the same one
type Lease struct {
	Binding
	// Run of icebath that holds it, and how often the lease changed hands, from 1
	Process    string
	Generation int64
	Expires    time.Time
	// It was taken over from a holder that let it go or let it run out, so what that holder left running must be looked at
	Reclaimed bool
}

// The lease row of the room as the querier reads it, with when it was released; false for no row
func leaseOf(ctx context.Context, q sqlitex.Querier, room string) (Lease, time.Time, bool, error) {
	lease := Lease{Binding: Binding{Room: room}}
	var expires int64
	var released sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT authority, epoch, process, generation, expires_at, released_at FROM leases WHERE room_id = ?`,
		room).Scan(&lease.Authority, &lease.Epoch, &lease.Process, &lease.Generation, &expires, &released)
	if errors.Is(err, sql.ErrNoRows) {
		return Lease{}, time.Time{}, false, nil
	}
	if err != nil {
		return Lease{}, time.Time{}, false, err
	}
	lease.Expires = time.UnixMilli(expires)
	return lease, moment(released), true, nil
}

// Whether the row read is the lease presented: the same host, epoch, run and generation
func (l Lease) same(row Lease) bool {
	return row.Authority == l.Authority && row.Epoch == l.Epoch && row.Process == l.Process && row.Generation == l.Generation
}

// Refusal of a lease that no longer holds its room: ErrNoRoom or ErrAuthority as the room went or changed hands, ErrStaleLease when the
// lease is another's now, was released or ran out
func (t *tx) holds(ctx context.Context, lease Lease) error {
	if _, err := hosted(ctx, t, lease.Binding); err != nil {
		return err
	}
	row, released, ok, err := leaseOf(ctx, t, lease.Room)
	if err != nil {
		return err
	}
	if !ok || !lease.same(row) || !released.IsZero() || !row.Expires.After(t.now) {
		return ErrStaleLease
	}
	return nil
}

// Takes the lease of the room for the run of icebath, for the time given: a lease nobody holds, one that ran out or was released, or
// one of another host or epoch is taken over under the next generation, and the run's own lease that still holds is renewed. How the
// preparation of the room stands is left as it is: a room that stalled stays so whoever takes it. ErrLeaseHeld while another run of
// this host holds it, ErrNoRoom for a room that is gone or disbanded, ErrAuthority for one that changed hands
func (s *Store) Acquire(ctx context.Context, binding Binding, process string, ttl time.Duration) (Lease, error) {
	room, err := ident(binding.Room, "id of a room")
	if err != nil {
		return Lease{}, err
	}
	if process, err = ident(process, "id of a run of icebath"); err != nil {
		return Lease{}, err
	}
	if ttl <= 0 {
		return Lease{}, refuse(causeInvalid, "A lease lasts some time.")
	}
	binding.Room = room
	var taken Lease
	err = s.write(ctx, func(t *tx) error {
		taken = Lease{}
		if _, err := hosted(ctx, t, binding); err != nil {
			return err
		}
		now, expires := t.stamp(), t.now.Add(ttl).UnixMilli()
		row, released, ok, err := leaseOf(ctx, t, room)
		if err != nil {
			return err
		}
		switch ours := ok && row.Authority == binding.Authority && row.Epoch == binding.Epoch; {
		case !ok:
			if _, err := t.ExecContext(ctx, `INSERT INTO leases (room_id, authority, epoch, process, generation, expires_at, acquired_at, `+
				`updated_at) VALUES (?, ?, ?, ?, 1, ?, ?, ?)`, room, binding.Authority, binding.Epoch, process, expires, now, now); err != nil {
				return err
			}
			taken = Lease{Binding: binding, Process: process, Generation: 1, Expires: time.UnixMilli(expires)}
		case ours && released.IsZero() && row.Expires.After(t.now) && row.Process == process:
			expires = max(expires, row.Expires.UnixMilli())
			if _, err := t.ExecContext(ctx, `UPDATE leases SET expires_at = ?, updated_at = ? WHERE room_id = ? AND generation = ?`, expires,
				now, room, row.Generation); err != nil {
				return err
			}
			taken = row
			taken.Expires = time.UnixMilli(expires)
		case ours && released.IsZero() && row.Expires.After(t.now):
			return ErrLeaseHeld
		default:
			changed, err := one(t.ExecContext(ctx, `UPDATE leases SET authority = ?, epoch = ?, process = ?, generation = generation + 1, `+
				`expires_at = ?, acquired_at = ?, updated_at = ?, released_at = NULL WHERE room_id = ? AND generation = ?`, binding.Authority,
				binding.Epoch, process, expires, now, now, room, row.Generation))
			if err != nil {
				return err
			}
			if !changed {
				return ErrLeaseHeld
			}
			taken = Lease{Binding: binding, Process: process, Generation: row.Generation + 1, Expires: time.UnixMilli(expires), Reclaimed: true}
		}
		return nil
	})
	if err != nil {
		return Lease{}, err
	}
	return taken, nil
}

// Makes the lease last the time given from now, never less than it already lasts; ErrStaleLease once it is no longer the room's
func (s *Store) Renew(ctx context.Context, lease Lease, ttl time.Duration) (Lease, error) {
	if ttl <= 0 {
		return Lease{}, refuse(causeInvalid, "A lease lasts some time.")
	}
	renewed := lease
	err := s.write(ctx, func(t *tx) error {
		if err := t.holds(ctx, lease); err != nil {
			return err
		}
		expires := t.now.Add(ttl)
		row, _, _, err := leaseOf(ctx, t, lease.Room)
		if err != nil {
			return err
		}
		if row.Expires.After(expires) {
			expires = row.Expires
		}
		changed, err := one(t.ExecContext(ctx, `UPDATE leases SET expires_at = ?, updated_at = ? WHERE room_id = ? AND authority = ? AND `+
			`process = ? AND generation = ? AND released_at IS NULL AND expires_at > ?`, expires.UnixMilli(), t.stamp(), lease.Room,
			lease.Authority, lease.Process, lease.Generation, t.stamp()))
		if err != nil {
			return err
		}
		if !changed {
			return ErrStaleLease
		}
		renewed = lease
		renewed.Expires, renewed.Reclaimed = time.UnixMilli(expires.UnixMilli()), false
		return nil
	})
	if err != nil {
		return Lease{}, err
	}
	return renewed, nil
}

// Lets the lease go so another run of icebath takes the room at once, which a run does as it stops. A lease let go before is left as it
// is; ErrStaleLease for one that is another's now or ran out, ErrTransition while a reply of the room still runs
func (s *Store) Release(ctx context.Context, lease Lease) error {
	return s.write(ctx, func(t *tx) error {
		if _, err := hosted(ctx, t, lease.Binding); err != nil {
			return err
		}
		row, released, ok, err := leaseOf(ctx, t, lease.Room)
		switch {
		case err != nil:
			return err
		case !ok || !lease.same(row):
			return ErrStaleLease
		case !released.IsZero():
			return nil
		case !row.Expires.After(t.now):
			return ErrStaleLease
		}
		var running bool
		if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM tasks WHERE room_id = ? AND status = 'running')`,
			lease.Room).Scan(&running); err != nil {
			return err
		}
		if running {
			return refuse(causeTransition, "The room can't be let go while one of its replies still runs.")
		}
		_, err = t.ExecContext(ctx, `UPDATE leases SET expires_at = ?, updated_at = ?, released_at = ? WHERE room_id = ? AND generation = ?`,
			t.stamp(), t.stamp(), t.stamp(), lease.Room, lease.Generation)
		return err
	})
}

// The lease of the room as it stands, and whether some run of icebath holds it now: false for a room nobody runs the replies of
func (s *Store) Lease(ctx context.Context, room string) (Lease, bool, error) {
	room, err := ident(room, "id of a room")
	if err != nil {
		return Lease{}, false, err
	}
	var lease Lease
	var held bool
	err = s.read(ctx, func(q sqlitex.Querier) error {
		row, released, ok, err := leaseOf(ctx, q, room)
		lease, held = row, ok && released.IsZero() && row.Expires.After(time.Now())
		return err
	})
	if err != nil {
		return Lease{}, false, err
	}
	return lease, held, nil
}
