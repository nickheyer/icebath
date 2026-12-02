package mail

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// How long the claim of an icebath on a delivery holds unless it renews it, which it does every third of that while it follows it
const Lease = 30 * time.Second

// Takes the delivery for the icebath of the process to follow: it waits, no other icebath's claim holds it, and in its lane it is the
// first that waits and nothing else is followed. The delivery as it stands, and whether it was taken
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

// Says the delivery the process holds is sent into the session as the run given, one more try of it; ErrStale once the process no longer
// holds it
func (s *Store) Launch(ctx context.Context, id, process, session, run string) (Delivery, error) {
	return s.move(ctx, id, func(t *tx) (bool, error) {
		return one(t.ExecContext(ctx, `UPDATE deliveries SET session = ?, run = ?, tries = tries + 1, expires_at = ?, updated_at = ?
			WHERE id = ? AND process = ? AND status IN (?, ?)`, session, run, t.now.Add(Lease).UnixMilli(), t.stamp(), id, process, Queued,
			Running))
	})
}

// Says the reply to the delivery the process holds began; ErrStale once the process no longer holds it
func (s *Store) Begin(ctx context.Context, id, process string) (Delivery, error) {
	return s.move(ctx, id, func(t *tx) (bool, error) {
		changed, err := one(t.ExecContext(ctx, `UPDATE deliveries SET status = ?, started_at = COALESCE(started_at, ?), updated_at = ?
			WHERE id = ? AND process = ? AND status = ?`, Running, t.stamp(), t.stamp(), id, process, Queued))
		if err != nil || changed {
			return changed, err
		}
		// Begun already, by an earlier step of the same try
		var status, holder string
		err = t.QueryRowContext(ctx, `SELECT status, process FROM deliveries WHERE id = ?`, id).Scan(&status, &holder)
		return err == nil && status == Running && holder == process, err
	})
}

// Renews the claim of the process on the delivery: the delivery as it stands, a stop asked of it among it, and false once the process no
// longer holds it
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

// Ends the delivery the process holds as the end says, and admits the answer that goes back to the bot that sent it in the same write,
// so no delivery ever ends without its answer; ErrStale once the process no longer holds it
func (s *Store) Finish(ctx context.Context, id, process string, end End) (Delivery, error) {
	return s.move(ctx, id, func(t *tx) (bool, error) {
		answered := ""
		if end.Answer != nil {
			if err := end.Answer.check(); err != nil {
				return false, err
			}
			if _, _, err := t.admit(ctx, *end.Answer, Guard{}); err != nil {
				return false, err
			}
			answered = end.Answer.ID
		}
		changed, err := one(t.ExecContext(ctx, `UPDATE deliveries SET status = ?, reason = ?, error = ?, reply = ?, silent = ?, answered = ?,
			process = '', expires_at = 0, ended_at = ?, updated_at = ? WHERE id = ? AND process = ? AND status IN (?, ?)`, end.Status,
			end.Reason, end.Error, end.Reply, flag(end.Silent), answered, t.stamp(), t.stamp(), id, process, Queued, Running))
		if err != nil || !changed {
			// The answer goes back only with the end it tells of
			return false, err
		}
		return true, nil
	})
}

// Puts the delivery the process holds back to wait for its place, the claim let go: cut says its icebath went away or stopped under it
// before its reply began. ErrStale once the process no longer holds it
func (s *Store) Requeue(ctx context.Context, id, process string, cut bool) (Delivery, error) {
	return s.move(ctx, id, func(t *tx) (bool, error) {
		return one(t.ExecContext(ctx, `UPDATE deliveries SET status = ?, process = '', expires_at = 0, run = '', started_at = NULL,
			cuts = cuts + ?, updated_at = ? WHERE id = ? AND process = ? AND status IN (?, ?)`, Queued, flag(cut), t.stamp(), id, process,
			Queued, Running))
	})
}

// Runs the move of a delivery within one write, and gives the delivery as it stands after it; ErrStale when the move found it changed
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

// Asks the delivery to stop, saying why: one that waits, was never given to its bot and no claim holds is cancelled at once, the answer
// that goes back to the bot that sent it admitted with it when one is given; any other keeps the ask, which the icebath that follows it
// acts on. The delivery as it stands, and whether it was cancelled at once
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
			answered := ""
			if answer != nil {
				if err := answer.check(); err != nil {
					return err
				}
				if _, _, err := t.admit(ctx, *answer, Guard{}); err != nil {
					return err
				}
				answered = answer.ID
			}
			cancelled, err = one(t.ExecContext(ctx, `UPDATE deliveries SET status = ?, reason = ?, error = ?, stop = ?, answered = ?,
				process = '', expires_at = 0, ended_at = ?, updated_at = ? WHERE id = ? AND status = ? AND run = '' AND
				(process = '' OR expires_at <= ?)`, Cancelled, Stopped, why, why, answered, t.stamp(), t.stamp(), id, Queued, t.stamp()))
			if err == nil && !cancelled {
				return ErrStale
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

// Lets go of the claim of the process on the delivery as it stands, so the next icebath that looks takes it up where it is
func (s *Store) Free(ctx context.Context, id, process string) error {
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `UPDATE deliveries SET expires_at = 0, updated_at = ? WHERE id = ? AND process = ? AND status IN (?, ?)`,
			t.stamp(), id, process, Queued, Running)
		return err
	})
}

// Lets go of every claim of the process, as its icebath stops: what still waits goes to the next icebath that looks, at once
func (s *Store) Leave(ctx context.Context, process string) error {
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `UPDATE deliveries SET expires_at = 0, updated_at = ? WHERE process = ? AND status IN (?, ?)`,
			t.stamp(), process, Queued, Running)
		return err
	})
}

// Deliveries an icebath should look at now, oldest first: those that wait with no claim holding them and come first in a lane where
// nothing is followed, every one that waits to a bot of a peer, those that waited past their queue wait without ever being given to
// their bot, and those whose claim ran out unrenewed, as their icebath went away
func (s *Store) Due(ctx context.Context) ([]Delivery, error) {
	var out []Delivery
	err := s.read(ctx, func(q sqlitex.Querier) error {
		now := time.Now().UnixMilli()
		var err error
		out, err = gather(q.QueryContext(ctx, `SELECT `+columns+` FROM deliveries d WHERE
			(d.status = ? AND (d.process = '' OR d.expires_at <= ?) AND (d.lane = '' OR NOT EXISTS (
				SELECT 1 FROM deliveries o WHERE o.lane = d.lane AND o.id <> d.id AND (
					(o.status IN (?, ?) AND o.process <> '' AND o.expires_at > ?) OR
					(o.status = ? AND (o.created_at < d.created_at OR o.created_at = d.created_at AND o.rowid < d.rowid))))))
			OR (d.status = ? AND d.run = '' AND d.wait_until > 0 AND d.wait_until <= ? AND (d.process = '' OR d.expires_at <= ?))
			OR (d.status = ? AND (d.process = '' OR d.expires_at <= ?))
			ORDER BY d.created_at, d.rowid`, Queued, now, Queued, Running, now, Queued, Queued, now, now, Running, now))
		return err
	})
	return out, err
}

// Takes the delivery for the icebath of the process whatever its place in its line, one no claim holds as its icebath went away or as it
// waited past its queue wait, so it alone settles what came of it; whether it was taken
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
