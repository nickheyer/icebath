package mail

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// Lease is the claim duration for an active delivery, renewed periodically while processing.
const Lease = 30 * time.Second

// Claim acquires a lease on the head-of-lane queued delivery for process.
func (s *Store) Claim(ctx context.Context, id, process string) (Delivery, bool, error) {
	var found Delivery
	var taken bool
	err := s.write(ctx, func(t *tx) error {
		var err error
		taken = false
		found, err = fetch(ctx, t, id)
		if err != nil {
			return err
		}
		now := t.stamp()
		if found.Status != Queued || found.Held(t.now) && found.Process != process {
			return nil
		}
		if lane := found.lane(); lane != "" {
			var ahead int
			err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM deliveries WHERE lane = ? AND id <> ? AND (
				(status = ? AND process <> '' AND expires_at > ?) OR status = ? AND (created_at < ? OR created_at = ? AND rowid <
				(SELECT rowid FROM deliveries WHERE id = ?)))`, lane, id, Running, now, Queued, millis(found.Created), millis(found.Created),
				id).Scan(&ahead)
			if err != nil {
				return err
			}
			if ahead > 0 {
				return nil
			}
		}
		taken, err = one(t.ExecContext(ctx, `UPDATE deliveries SET process = ?, expires_at = ?, updated_at = ? WHERE id = ? AND status = ?`,
			process, t.now.Add(Lease).UnixMilli(), now, id, Queued))
		if err != nil || !taken {
			return err
		}
		found, err = fetch(ctx, t, id)
		return err
	})
	return found, taken, err
}

// Launch records the assigned session and run ID and increments Tries, returning ErrStale if the lease was lost.
func (s *Store) Launch(ctx context.Context, id, process, session, run string) (Delivery, error) {
	return s.move(ctx, id, func(t *tx) (bool, error) {
		return one(t.ExecContext(ctx, `UPDATE deliveries SET session = ?, run = ?, tries = tries + 1, expires_at = ?, updated_at = ?
			WHERE id = ? AND process = ? AND status IN (?, ?)`, session, run, t.now.Add(Lease).UnixMilli(), t.stamp(), id, process, Queued,
			Running))
	})
}

// Begin transitions a leased delivery to Running, returning ErrStale if the lease was lost.
func (s *Store) Begin(ctx context.Context, id, process string) (Delivery, error) {
	return s.move(ctx, id, func(t *tx) (bool, error) {
		changed, err := one(t.ExecContext(ctx, `UPDATE deliveries SET status = ?, started_at = COALESCE(started_at, ?), updated_at = ?
			WHERE id = ? AND process = ? AND status = ?`, Running, t.stamp(), t.stamp(), id, process, Queued))
		if err != nil || changed {
			return changed, err
		}
		// Allow idempotent retries when already Running under the same lease.
		var status, holder string
		err = t.QueryRowContext(ctx, `SELECT status, process FROM deliveries WHERE id = ?`, id).Scan(&status, &holder)
		return err == nil && status == Running && holder == process, err
	})
}

// Renew extends the delivery lease for process and reports whether it is still active.
func (s *Store) Renew(ctx context.Context, id, process string) (Delivery, bool, error) {
	var found Delivery
	var held bool
	err := s.write(ctx, func(t *tx) error {
		var err error
		held, err = one(t.ExecContext(ctx, `UPDATE deliveries SET expires_at = ? WHERE id = ? AND process = ? AND status IN (?, ?)`,
			t.now.Add(Lease).UnixMilli(), id, process, Queued, Running))
		if err != nil {
			return err
		}
		found, err = fetch(ctx, t, id)
		return err
	})
	return found, held, err
}

// Finish marks a leased delivery terminal and atomically inserts any answer delivery, returning ErrStale if the lease was lost.
func (s *Store) Finish(ctx context.Context, id, process string, end End) (Delivery, error) {
	return s.move(ctx, id, func(t *tx) (bool, error) {
		answered, err := t.answer(ctx, id, end.Answer)
		if err != nil {
			return false, err
		}
		changed, err := one(t.ExecContext(ctx, `UPDATE deliveries SET status = ?, reason = ?, error = ?, reply = ?, silent = ?, answered = ?,
			process = '', expires_at = 0, ended_at = ?, updated_at = ? WHERE id = ? AND process = ? AND status IN (?, ?)`, end.Status,
			end.Reason, end.Error, end.Reply, flag(end.Silent), answered, t.stamp(), t.stamp(), id, process, Queued, Running))
		if err != nil || !changed {
			// Keep the transaction atomic so an answer is never inserted if Finish fails.
			return false, err
		}
		return true, t.joined(ctx, id)
	})
}

// Settle ends an unleased relayed delivery with end and atomically inserts any answer delivery. It reports false with the stored
// delivery when the delivery already ended, so the first outcome stands.
func (s *Store) Settle(ctx context.Context, id string, end End) (Delivery, bool, error) {
	var found Delivery
	var changed bool
	err := s.write(ctx, func(t *tx) error {
		var err error
		changed = false
		if found, err = fetch(ctx, t, id); err != nil || Ended(found.Status) {
			return err
		}
		answered, err := t.answer(ctx, id, end.Answer)
		if err != nil {
			return err
		}
		if changed, err = one(t.ExecContext(ctx, `UPDATE deliveries SET status = ?, reason = ?, error = ?, reply = ?, silent = ?,
			answered = ?, process = '', expires_at = 0, ended_at = ?, updated_at = ? WHERE id = ? AND status IN (?, ?)`, end.Status, end.Reason,
			end.Error, end.Reply, flag(end.Silent), answered, t.stamp(), t.stamp(), id, Queued, Running)); err != nil || !changed {
			return err
		}
		if err := t.joined(ctx, id); err != nil {
			return err
		}
		found, err = fetch(ctx, t, id)
		return err
	})
	return found, changed, err
}

// Requeue returns a leased delivery to Queued, incrementing Cuts when interrupted before the reply began.
func (s *Store) Requeue(ctx context.Context, id, process string, cut bool) (Delivery, error) {
	return s.move(ctx, id, func(t *tx) (bool, error) {
		return one(t.ExecContext(ctx, `UPDATE deliveries SET status = ?, process = '', expires_at = 0, run = '', started_at = NULL,
			cuts = cuts + ?, updated_at = ? WHERE id = ? AND process = ? AND status IN (?, ?)`, Queued, flag(cut), t.stamp(), id, process,
			Queued, Running))
	})
}

// answer admits the answer of delivery id and returns its ID. It returns empty when there is no answer, or while the delivery's fan-out
// group is still open, because its members are answered together. A member that ends after its group was answered gets its own answer, so
// a late reply still reaches the sender.
func (t *tx) answer(ctx context.Context, id string, answer *Mail) (string, error) {
	if answer == nil {
		return "", nil
	}
	var joined string
	err := t.QueryRowContext(ctx, `SELECT f.joined FROM deliveries d JOIN fans f ON f.id = d.fan WHERE d.id = ?`, id).Scan(&joined)
	switch {
	case err == nil && joined == "":
		return "", nil
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return "", err
	}
	if err := answer.check(); err != nil {
		return "", err
	}
	if _, _, err := t.admit(ctx, *answer, Guard{}); err != nil {
		return "", err
	}
	return answer.ID, nil
}

// move runs a delivery state transition inside a write transaction, returning ErrStale if no row matched.
func (s *Store) move(ctx context.Context, id string, change func(t *tx) (bool, error)) (Delivery, error) {
	var found Delivery
	err := s.write(ctx, func(t *tx) error {
		changed, err := change(t)
		if err != nil {
			return err
		}
		if !changed {
			if _, err := fetch(ctx, t, id); err != nil {
				return err
			}
			return ErrStale
		}
		found, err = fetch(ctx, t, id)
		return err
	})
	return found, err
}

// Ask requests cancellation of a delivery, cancelling immediately if unlaunched and unleased, or recording the stop reason otherwise. A
// relayed delivery a client already claimed keeps running until the client reports how the stop ended.
func (s *Store) Ask(ctx context.Context, id, why string, answer *Mail) (Delivery, bool, error) {
	var found Delivery
	var cancelled bool
	err := s.write(ctx, func(t *tx) error {
		var err error
		cancelled = false
		found, err = fetch(ctx, t, id)
		if err != nil || Ended(found.Status) {
			return err
		}
		if found.Status == Queued && found.Run == "" && !found.Held(t.now) {
			var answered string
			if answered, err = t.answer(ctx, id, answer); err != nil {
				return err
			}
			cancelled, err = one(t.ExecContext(ctx, `UPDATE deliveries SET status = ?, reason = ?, error = ?, stop = ?, answered = ?,
				process = '', expires_at = 0, ended_at = ?, updated_at = ? WHERE id = ? AND status = ? AND run = '' AND
				(process = '' OR expires_at <= ?)`, Cancelled, Stopped, why, why, answered, t.stamp(), t.stamp(), id, Queued, t.stamp()))
			if err == nil && !cancelled {
				return ErrStale
			}
			if err == nil {
				err = t.joined(ctx, id)
			}
		} else {
			_, err = t.ExecContext(ctx, `UPDATE deliveries SET stop = ?, updated_at = ? WHERE id = ? AND stop = ''`, why, t.stamp(), id)
		}
		if err != nil {
			return err
		}
		found, err = fetch(ctx, t, id)
		return err
	})
	return found, cancelled, err
}

// Free releases the lease on id owned by process.
func (s *Store) Free(ctx context.Context, id, process string) error {
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `UPDATE deliveries SET expires_at = 0, updated_at = ? WHERE id = ? AND process = ? AND status IN (?, ?)`,
			t.stamp(), id, process, Queued, Running)
		return err
	})
}

// Leave releases all active delivery leases owned by process on shutdown.
func (s *Store) Leave(ctx context.Context, process string) error {
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `UPDATE deliveries SET expires_at = 0, updated_at = ? WHERE process = ? AND status IN (?, ?)`,
			t.stamp(), process, Queued, Running)
		return err
	})
}

// Due returns deliveries ready for processing: unleased lane heads, peer deliveries, queue-expired items, and expired leases. Relayed
// deliveries wait for a client instead, so they are never due here.
func (s *Store) Due(ctx context.Context) ([]Delivery, error) {
	var out []Delivery
	err := s.read(ctx, func(q sqlitex.Querier) error {
		now := time.Now().UnixMilli()
		var err error
		out, err = gather(q.QueryContext(ctx, `SELECT `+columns+` FROM deliveries d WHERE d.link = '' AND (
			(d.status = ? AND (d.process = '' OR d.expires_at <= ?) AND (d.lane = '' OR NOT EXISTS (
				SELECT 1 FROM deliveries o WHERE o.lane = d.lane AND o.id <> d.id AND (
					(o.status IN (?, ?) AND o.process <> '' AND o.expires_at > ?) OR
					(o.status = ? AND (o.created_at < d.created_at OR o.created_at = d.created_at AND o.rowid < d.rowid))))))
			OR (d.status = ? AND d.run = '' AND d.wait_until > 0 AND d.wait_until <= ? AND (d.process = '' OR d.expires_at <= ?))
			OR (d.status = ? AND (d.process = '' OR d.expires_at <= ?)))
			ORDER BY d.created_at, d.rowid`, Queued, now, Queued, Running, now, Queued, Queued, now, now, Running, now))
		return err
	})
	return out, err
}

// Adopt acquires a lease on an unleased or expired delivery regardless of lane order.
func (s *Store) Adopt(ctx context.Context, id, process string) (Delivery, bool, error) {
	var found Delivery
	var taken bool
	err := s.write(ctx, func(t *tx) error {
		var err error
		taken, err = one(t.ExecContext(ctx, `UPDATE deliveries SET process = ?, expires_at = ?, updated_at = ? WHERE id = ? AND
			status IN (?, ?) AND (process = '' OR expires_at <= ? OR process = ?)`, process, t.now.Add(Lease).UnixMilli(), t.stamp(), id,
			Queued, Running, t.stamp(), process))
		if err != nil {
			return err
		}
		found, err = fetch(ctx, t, id)
		return err
	})
	return found, taken, err
}
