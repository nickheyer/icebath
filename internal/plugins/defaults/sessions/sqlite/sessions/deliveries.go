package sessions

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
)

// The delivery obligations in delivery_obligations: the verbs of sessions.Deliveries, which the gateway calls around each final reply it
// sends, and the sweeps that take up a reply left owed, when a process starts and when an app connection comes back. Every write waits
// at most authority.LedgerPatience for the store, and every read the same bound. The owner of a row is the process key of the process
// that recorded or claimed it, and NULL for a reply that a stopped process left behind.

// deliveries is the facet that keeps the final replies owed to chats
type deliveries struct{ s *store }

// obligColumns lists the columns of a delivery_obligations row in the order scanOblig reads them, with an empty text for each NULL
const obligColumns = `obligation_id, session_key, platform, chat_id, COALESCE(thread_id, ''), content, profile, state, attempts, created_at,
	updated_at, COALESCE(owner, ''), COALESCE(last_error, '')`

// obligOwed is the condition of a row still owed to its chat: the states for which authority.ObligationState.Owed reports true
const obligOwed = `state IN ('pending', 'attempting', 'failed')`

// obligStamp sets updated_at to the time it is given, or to a microsecond past the stored time when the time given is not later, so
// every write moves the time that Retry compares, also when the clock stepped back or two writes read the same clock
const obligStamp = `updated_at = MAX(?, updated_at + 0.000001)`

// obligRow is a delivery_obligations row as scanOblig reads it, with the error of its last send in failure
type obligRow struct {
	obligation       authority.Obligation
	state            authority.ObligationState
	attempts         int
	created, updated float64
	owner, failure   string
}

// scanOblig reads one row of obligColumns
func scanOblig(scan func(dest ...any) error) (obligRow, error) {
	var r obligRow
	var state string
	o := &r.obligation
	err := scan(&o.ID, &o.SessionKey, &o.Platform, &o.Chat, &o.Thread, &o.Content, &o.Profile, &state, &r.attempts, &r.created, &r.updated,
		&r.owner, &r.failure)
	r.state = authority.ObligationState(state)
	return r, err
}

// queryOblig runs a query over obligColumns and returns its rows
func queryOblig(ctx context.Context, q querier, query string, args ...any) ([]obligRow, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []obligRow
	for rows.Next() {
		r, err := scanOblig(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// spent reports whether a sweep at the time given abandons the row: it spent authority.ObligationMaxAttempts sends, or it was recorded
// more than authority.ObligationStaleAfter before that time
func (r obligRow) spent(at float64) bool {
	return r.attempts >= authority.ObligationMaxAttempts || at-r.created > authority.ObligationStaleAfter.Seconds()
}

// claimed returns the row as the claim of a sweep: one more attempt, the error the row had before the claim, and the marker for its cause
// when the send needs one. A flood refusal takes the flood marker and a claim after a reconnect the reconnect marker, and a claim of the
// boot sweep for any other cause takes none, because the restart marker the caller sends applies to it
func (r obligRow) claimed(marked, runtime, flood bool) authority.ClaimedObligation {
	claim := authority.ClaimedObligation{Obligation: r.obligation, Attempts: r.attempts + 1, NeedsMarker: marked, Runtime: runtime,
		LastError: r.failure}
	switch {
	case !marked:
	case flood:
		claim.Marker = authority.ObligationFloodMarker
	case runtime:
		claim.Marker = authority.ObligationReconnectedMarker
	}
	return claim
}

// obligCheck checks the id, session key, chat app and chat of the obligation with authority.Identity, before a verb opens a transaction
func obligCheck(obligation authority.Obligation) error {
	for _, field := range []struct{ name, value string }{{"obligation_id", obligation.ID}, {"session_key", obligation.SessionKey},
		{"platform", obligation.Platform}, {"chat_id", obligation.Chat}} {
		if err := authority.Identity(field.name, field.value); err != nil {
			return err
		}
	}
	return nil
}

// obligClock returns the time given, and the clock of the store for the zero time
func obligClock(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now()
	}
	return t
}

// obligPrune deletes the delivered and abandoned rows not updated within authority.ObligationRetention before the time given, and then,
// past authority.ObligationMaxRows rows, the oldest updated rows: delivered ones first, then abandoned ones, then the rest. A table full
// of owed rows loses its oldest owed rows, so the table never grows past the cap
func obligPrune(ctx context.Context, tx *sql.Tx, at float64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM delivery_obligations WHERE state IN ('delivered', 'abandoned') AND updated_at < ?`,
		at-authority.ObligationRetention.Seconds()); err != nil {
		return err
	}
	var total int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM delivery_obligations`).Scan(&total); err != nil {
		return err
	}
	if total <= authority.ObligationMaxRows {
		return nil
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM delivery_obligations WHERE obligation_id IN (SELECT obligation_id FROM delivery_obligations
		ORDER BY CASE state WHEN 'delivered' THEN 0 WHEN 'abandoned' THEN 1 ELSE 2 END, updated_at, obligation_id LIMIT ?)`,
		total-authority.ObligationMaxRows)
	return err
}

// obligChange runs the statement inside the write and reports whether it changed exactly the one row it names
func obligChange(ctx context.Context, tx *sql.Tx, query string, args ...any) (bool, error) {
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return false, err
	}
	return asyncChanged(result)
}

// obligAbandoned logs the rows that a sweep abandoned, once its write committed
func obligAbandoned(rows []obligRow) {
	for _, r := range rows {
		log.Warn().Str("obligation", r.obligation.ID).Str("platform", r.obligation.Platform).Str("profile", r.obligation.Profile).
			Int("attempts", r.attempts).
			Msg("A reply owed to a chat used up its sends or grew too old, so it was abandoned and is not sent again")
	}
}

// write runs fn in one write transaction that waits at most authority.LedgerPatience for the store
func (d deliveries) write(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return d.s.writeWithin(ctx, authority.LedgerPatience, fn)
}

// read runs fn on one reader of the store within authority.LedgerPatience, as readWithin gives it. A disk I/O error runs fn again, so fn
// sets every answer it gives from its start
func (d deliveries) read(ctx context.Context, fn func(q querier) error) error {
	return d.s.readWithin(ctx, authority.LedgerPatience, fn)
}

// Record records the obligation before its first send: pending, no attempt spent, owned by this process and stamped now, in place of an
// earlier row with its id. The same write prunes the table. The refusals of the obligation's identity texts, and sessions.ErrNoProcess
// for a process without a key, come before the write.
func (d deliveries) Record(ctx context.Context, obligation authority.Obligation) error {
	if err := obligCheck(obligation); err != nil {
		return err
	}
	owner := d.s.self()
	if owner == "" {
		return sessions.ErrNoProcess
	}
	profile := authority.ObligationProfile(obligation.Profile)
	return d.write(ctx, func(tx *sql.Tx) error {
		created := now()
		updated := created
		var prior float64
		switch err := tx.QueryRowContext(ctx, `SELECT updated_at FROM delivery_obligations WHERE obligation_id = ?`, obligation.ID).
			Scan(&prior); {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		default:
			// The row it replaces may carry a time the clock has not reached, and Retry must see the new row as a change
			updated = max(updated, prior+0.000001)
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO delivery_obligations (obligation_id, session_key, platform, chat_id,
			thread_id, content, state, attempts, created_at, updated_at, owner, last_error, profile)
			VALUES (?, ?, ?, ?, NULLIF(?, ''), ?, 'pending', 0, ?, ?, ?, NULL, ?)`, obligation.ID, obligation.SessionKey, obligation.Platform,
			obligation.Chat, obligation.Thread, obligation.Content, created, updated, owner, profile); err != nil {
			return err
		}
		return obligPrune(ctx, tx, created)
	})
}

// RecordCrashLeft records a reply that a stopped process saved but never recorded, attempting and with no owner, unless a row with the
// id exists or a row with the same session key and content was recorded at or after since. A zero since counts every row.
func (d deliveries) RecordCrashLeft(ctx context.Context, obligation authority.Obligation, since time.Time) error {
	if err := obligCheck(obligation); err != nil {
		return err
	}
	var after float64
	if !since.IsZero() {
		after = seconds(since)
	}
	profile := authority.ObligationProfile(obligation.Profile)
	return d.write(ctx, func(tx *sql.Tx) error {
		at := now()
		_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO delivery_obligations (obligation_id, session_key, platform, chat_id, thread_id,
			content, state, attempts, created_at, updated_at, owner, last_error, profile)
			SELECT ?, ?, ?, ?, NULLIF(?, ''), ?, 'attempting', 0, ?, ?, NULL, NULL, ?
			WHERE NOT EXISTS (SELECT 1 FROM delivery_obligations WHERE session_key = ? AND content = ? AND created_at >= ?)`, obligation.ID,
			obligation.SessionKey, obligation.Platform, obligation.Chat, obligation.Thread, obligation.Content, at, at, profile,
			obligation.SessionKey, obligation.Content, after)
		return err
	})
}

// MarkAttempting marks the obligation attempting while its send runs, clears its error and stamps it, whoever owns it.
func (d deliveries) MarkAttempting(ctx context.Context, id string) error {
	return d.mark(ctx, id, authority.ObligationAttempting, "")
}

// MarkDelivered marks the obligation delivered, clears its error and stamps it, whoever owns it.
func (d deliveries) MarkDelivered(ctx context.Context, id string) error {
	return d.mark(ctx, id, authority.ObligationDelivered, "")
}

// MarkFailed marks the obligation failed with the error of its send and stamps it, whoever owns it.
func (d deliveries) MarkFailed(ctx context.Context, id, failure string) error {
	return d.mark(ctx, id, authority.ObligationFailed, failure)
}

// mark sets the state of the obligation and its error, the way authority.ObligationError keeps failure and NULL when that is empty, and
// stamps it, whoever owns it. An id that authority.Identity refuses is refused before the write
func (d deliveries) mark(ctx context.Context, id string, state authority.ObligationState, failure string) error {
	if err := authority.Identity("obligation_id", id); err != nil {
		return err
	}
	stored := authority.ObligationError(failure)
	return d.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE delivery_obligations SET state = ?, last_error = NULLIF(?, ''), `+obligStamp+`
			WHERE obligation_id = ?`, string(state), stored, now(), id)
		return err
	})
}

// ReleaseRuntimeClaim returns an attempting row of this process to failed with the error, the attempt of its claim refunded, never below
// zero, and answers whether it did. A process without a key answers false without touching the store.
func (d deliveries) ReleaseRuntimeClaim(ctx context.Context, id, failure string) (bool, error) {
	if err := authority.Identity("obligation_id", id); err != nil {
		return false, err
	}
	self := d.s.self()
	if self == "" {
		return false, nil
	}
	stored := authority.ObligationError(failure)
	released := false
	err := d.write(ctx, func(tx *sql.Tx) error {
		var err error
		released, err = obligChange(ctx, tx, `UPDATE delivery_obligations SET state = 'failed', attempts = MAX(attempts - 1, 0),
			last_error = NULLIF(?, ''), `+obligStamp+` WHERE obligation_id = ? AND state = 'attempting' AND owner = ?`, stored, now(), id, self)
		return err
	})
	if err != nil {
		return false, err
	}
	return released, nil
}

// Owners returns the distinct owners of the owed rows, sorted, with an empty string for the rows no process owns.
func (d deliveries) Owners(ctx context.Context) ([]string, error) {
	var out []string
	err := d.read(ctx, func(q querier) error {
		out = nil
		rows, err := q.QueryContext(ctx, `SELECT DISTINCT COALESCE(owner, '') FROM delivery_obligations WHERE `+obligOwed+` ORDER BY 1`)
		if err != nil {
			return err
		}
		out, err = collect(rows)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Recover is the boot sweep over the owed rows of gone owners, the oldest recorded first, in one write that reads the rows again: each is
// abandoned when spent, left alone when the sweep does not reach its app connection, adopted while a flood wait runs, and claimed for this
// process otherwise. sessions.ErrNoProcess refuses a process without a key before the write.
func (d deliveries) Recover(ctx context.Context, sweep sessions.DeliverySweep) ([]authority.ClaimedObligation, error) {
	self := d.s.self()
	if self == "" {
		return nil, sessions.ErrNoProcess
	}
	when := obligClock(sweep.Now)
	at := seconds(when)
	var claimed []authority.ClaimedObligation
	var abandoned []obligRow
	err := d.write(ctx, func(tx *sql.Tx) error {
		claimed, abandoned = nil, nil
		rows, err := queryOblig(ctx, tx, `SELECT `+obligColumns+` FROM delivery_obligations WHERE `+obligOwed+`
			ORDER BY created_at, obligation_id`)
		if err != nil {
			return err
		}
		for _, r := range rows {
			// A row of this process, or of an owner the caller did not judge gone, belongs to a live process
			if r.owner == self || !sweep.Gone(r.owner) {
				continue
			}
			if r.spent(at) {
				if _, err := obligChange(ctx, tx, `UPDATE delivery_obligations SET state = 'abandoned', `+obligStamp+` WHERE obligation_id = ?`,
					at, r.obligation.ID); err != nil {
					return err
				}
				abandoned = append(abandoned, r)
				continue
			}
			// A claim spends an attempt, which a row this process cannot send would lose for nothing
			if !sweep.Reaches(r.obligation.Platform, r.obligation.Profile) {
				continue
			}
			claim, took, err := recoverRow(ctx, tx, r, self, when)
			if err != nil {
				return err
			}
			if took {
				claimed = append(claimed, claim)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	obligAbandoned(abandoned)
	return claimed, nil
}

// recoverRow takes up one owed row of a gone owner inside the boot sweep, which already abandoned the row when it was spent and left it
// alone when this process cannot send it. A failed row that a flood refused is adopted while the wait of the chat app runs, and any
// other row is claimed, each guarded on the owner the sweep read. It reports false when the row changed hands since that read
func recoverRow(ctx context.Context, tx *sql.Tx, r obligRow, self string, when time.Time) (authority.ClaimedObligation, bool, error) {
	flood := r.state == authority.ObligationFailed && authority.IsFlood(r.failure)
	if flood {
		if notBefore := authority.FloodNotBefore(fromSeconds(r.updated), r.failure); when.Before(notBefore) {
			took, err := obligChange(ctx, tx, `UPDATE delivery_obligations SET owner = ? WHERE obligation_id = ? AND COALESCE(owner, '') = ?`,
				self, r.obligation.ID, r.owner)
			return authority.ClaimedObligation{Obligation: r.obligation, Attempts: r.attempts, LastError: r.failure, Adopted: true,
				NotBefore: notBefore}, took, err
		}
	}
	// The claim starts a send, so the row leaves pending or failed for attempting in the same update, and a flood row drops the refusal
	// whose wait is over
	took, err := obligChange(ctx, tx, `UPDATE delivery_obligations SET owner = ?, state = 'attempting', attempts = attempts + 1,
		last_error = CASE WHEN ? THEN NULL ELSE last_error END, `+obligStamp+` WHERE obligation_id = ? AND COALESCE(owner, '') = ?`,
		self, boolInt(flood), seconds(when), r.obligation.ID, r.owner)
	// A pending row that never spent an attempt was never sent, so it goes out plainly
	return r.claimed(r.state != authority.ObligationPending || r.attempts > 0, false, flood), took, err
}

// RetryCandidates returns the failed rows of this process on the chat app with the profile, the oldest recorded first. A process without
// a key reads nothing without touching the store.
func (d deliveries) RetryCandidates(ctx context.Context, platform, profile string) ([]authority.RetryCandidate, error) {
	if err := authority.Identity("platform", platform); err != nil {
		return nil, err
	}
	self := d.s.self()
	if self == "" {
		return nil, nil
	}
	expected := authority.ObligationProfile(profile)
	var out []authority.RetryCandidate
	err := d.read(ctx, func(q querier) error {
		out = nil
		rows, err := q.QueryContext(ctx, `SELECT obligation_id, updated_at, COALESCE(last_error, ''), attempts FROM delivery_obligations
			WHERE state = 'failed' AND platform = ? AND profile = ? AND owner = ? ORDER BY created_at, obligation_id`, platform, expected, self)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var candidate authority.RetryCandidate
			var updated float64
			if err := rows.Scan(&candidate.ID, &updated, &candidate.LastError, &candidate.Attempts); err != nil {
				return err
			}
			candidate.Updated = fromSeconds(updated)
			out = append(out, candidate)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Retry is the runtime sweep of one app connection over the due items, in their order, in one write that reads the rows again: a row
// still as its candidate read it is abandoned when spent, left alone before its time, and claimed for another send with a marker
// otherwise. A process without a key, and no due items, return nothing without touching the store.
func (d deliveries) Retry(ctx context.Context, platform, profile string, when time.Time,
	due []authority.RetryDue) ([]authority.ClaimedObligation, error) {
	if err := authority.Identity("platform", platform); err != nil {
		return nil, err
	}
	self := d.s.self()
	if self == "" || len(due) == 0 {
		return nil, nil
	}
	expected := authority.ObligationProfile(profile)
	when = obligClock(when)
	at := seconds(when)
	var claimed []authority.ClaimedObligation
	var abandoned []obligRow
	err := d.write(ctx, func(tx *sql.Tx) error {
		claimed, abandoned = nil, nil
		rows, err := queryOblig(ctx, tx, `SELECT `+obligColumns+` FROM delivery_obligations WHERE state = 'failed' AND platform = ?`, platform)
		if err != nil {
			return err
		}
		current := make(map[string]obligRow, len(rows))
		for _, r := range rows {
			current[r.obligation.ID] = r
		}
		for _, item := range due {
			r, ok := current[item.ID]
			// Only this process instance and this app connection retry the row, so a reused pid or another bot never sends it
			if !ok || r.owner != self || r.obligation.Profile != expected {
				continue
			}
			// A row that changed since the candidate read is left for the next read, which decides its time again
			if !fromSeconds(r.updated).Equal(item.Updated) || r.failure != item.LastError || r.attempts != item.Attempts {
				continue
			}
			if r.spent(at) {
				took, err := obligChange(ctx, tx, `UPDATE delivery_obligations SET state = 'abandoned', `+obligStamp+`
					WHERE obligation_id = ? AND state = 'failed' AND owner = ?`, at, r.obligation.ID, self)
				if err != nil {
					return err
				}
				if took {
					abandoned = append(abandoned, r)
				}
				continue
			}
			if when.Before(item.NotBefore) {
				continue
			}
			// The claim is a fresh attempt, so the error of the last one goes
			took, err := obligChange(ctx, tx, `UPDATE delivery_obligations SET state = 'attempting', attempts = attempts + 1, last_error = NULL,
				`+obligStamp+` WHERE obligation_id = ? AND state = 'failed' AND owner = ?`, at, r.obligation.ID, self)
			if err != nil {
				return err
			}
			if took {
				claimed = append(claimed, r.claimed(true, true, authority.IsFlood(r.failure)))
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	obligAbandoned(abandoned)
	return claimed, nil
}

// Failed returns the failed rows of this process, the oldest recorded first. A process without a key reads nothing without touching the
// store.
func (d deliveries) Failed(ctx context.Context) ([]authority.FailedObligation, error) {
	self := d.s.self()
	if self == "" {
		return nil, nil
	}
	var out []authority.FailedObligation
	err := d.read(ctx, func(q querier) error {
		out = nil
		rows, err := q.QueryContext(ctx, `SELECT platform, profile, updated_at, COALESCE(last_error, ''), attempts, created_at
			FROM delivery_obligations WHERE state = 'failed' AND owner = ? ORDER BY created_at, obligation_id`, self)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var row authority.FailedObligation
			var updated, created float64
			if err := rows.Scan(&row.Platform, &row.Profile, &updated, &row.LastError, &row.Attempts, &created); err != nil {
				return err
			}
			row.Updated, row.Created = fromSeconds(updated), fromSeconds(created)
			out = append(out, row)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
