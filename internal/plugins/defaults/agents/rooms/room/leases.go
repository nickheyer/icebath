package room

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// LeaseTTL is the lease duration for room execution; holders renew at half TTL before another worker can take over.
const LeaseTTL = 30 * time.Second

// Binding identifies a room along with the host authority and epoch fenced on writes.
type Binding struct {
	Room string
	// Authority is the hosting icebath instance ID, and Epoch increments on each ownership transfer.
	Authority string
	Epoch     int64
}

// Lease grants exclusive room execution rights to a single icebath process.
type Lease struct {
	Binding
	// Process is the holding instance process ID, and Generation increments on each acquisition.
	Process    string
	Generation int64
	Expires    time.Time
	// Reclaimed reports whether this lease took over from an expired or released holder with leftover tasks that may need inspection.
	Reclaimed bool
}

// leaseOf loads the current lease row and release timestamp for room, returning false if none exists.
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

// same reports whether two leases share authority, epoch, process, and generation.
func (l Lease) same(row Lease) bool {
	return row.Authority == l.Authority && row.Epoch == l.Epoch && row.Process == l.Process && row.Generation == l.Generation
}

// holds verifies that lease is still the active, unexpired owner for the room.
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

// Acquire claims or renews the room lease for process over ttl.
// Unclaimed, expired, released, or foreign leases are taken over under the next generation with Reclaimed set.
func (s *Store) Acquire(ctx context.Context, binding Binding, process string, ttl time.Duration) (Lease, error) {
	room, err := ident(binding.Room, "room id")
	if err != nil {
		return Lease{}, err
	}
	if process, err = ident(process, "icebath run id"); err != nil {
		return Lease{}, err
	}
	if ttl <= 0 {
		return Lease{}, refuse(causeInvalid, "Lease TTL must be positive.")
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

// Renew extends an active lease by ttl without shortening an existing later deadline.
func (s *Store) Renew(ctx context.Context, lease Lease, ttl time.Duration) (Lease, error) {
	if ttl <= 0 {
		return Lease{}, refuse(causeInvalid, "Lease TTL must be positive.")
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

// Release frees the room lease immediately on shutdown unless a task is still running.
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
			return refuse(causeTransition, "Cannot release room lease while a reply task is running.")
		}
		_, err = t.ExecContext(ctx, `UPDATE leases SET expires_at = ?, updated_at = ?, released_at = ? WHERE room_id = ? AND generation = ?`,
			t.stamp(), t.stamp(), t.stamp(), lease.Room, lease.Generation)
		return err
	})
}

// Lease returns the current room lease and reports whether it is actively held.
func (s *Store) Lease(ctx context.Context, room string) (Lease, bool, error) {
	room, err := ident(room, "room id")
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
