package sessions

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
)

// delivery_obligations tracks final replies owed to chats across startup and reconnect sweeps. Every read and write waits at most
// authority.LedgerPatience. Row owners are process keys (NULL when left behind by a stopped process).

// deliveries stores final replies pending delivery to chats.
type deliveries struct{ s *store }

// obligColumns lists delivery_obligations columns in scanOblig order, substituting empty strings for NULL values.
const obligColumns = `obligation_id, session_key, platform, chat_id, COALESCE(thread_id, ''), content, profile, state, attempts, created_at,
	updated_at, COALESCE(owner, ''), COALESCE(last_error, '')`

// obligOwed matches rows still pending delivery (where authority.ObligationState.Owed is true).
const obligOwed = `state IN ('pending', 'attempting', 'failed')`

// obligStamp advances updated_at to at or past the stored value so Retry detects subsequent writes even if the clock steps backward.
const obligStamp = `updated_at = MAX(?, updated_at + 0.000001)`

// obligRow represents a delivery_obligations row returned by scanOblig, with the last send error in failure.
type obligRow struct {
	obligation       authority.Obligation
	state            authority.ObligationState
	attempts         int
	created, updated float64
	owner, failure   string
}

// scanOblig scans one row ordered by obligColumns.
func scanOblig(scan func(dest ...any) error) (obligRow, error) {
	var r obligRow
	var state string
	o := &r.obligation
	err := scan(&o.ID, &o.SessionKey, &o.Platform, &o.Chat, &o.Thread, &o.Content, &o.Profile, &state, &r.attempts, &r.created, &r.updated,
		&r.owner, &r.failure)
	r.state = authority.ObligationState(state)
	return r, err
}

// queryOblig runs a query over obligColumns and returns matching rows.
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

// spent reports whether the row exhausted authority.ObligationMaxAttempts or expired past authority.ObligationStaleAfter by at.
func (r obligRow) spent(at float64) bool {
	return r.attempts >= authority.ObligationMaxAttempts || at-r.created > authority.ObligationStaleAfter.Seconds()
}

// claimed builds an ObligationClaim with one added attempt, the prior error, and a cause marker when applicable (flood or reconnect).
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

// obligCheck validates obligation ID, session key, platform, and chat ID before opening a transaction.
func obligCheck(obligation authority.Obligation) error {
	for _, field := range []struct{ name, value string }{{"obligation_id", obligation.ID}, {"session_key", obligation.SessionKey},
		{"platform", obligation.Platform}, {"chat_id", obligation.Chat}} {
		if err := authority.Identity(field.name, field.value); err != nil {
			return err
		}
	}
	return nil
}

// obligClock returns at if non-zero, or the current store time.
func obligClock(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now()
	}
	return t
}

// obligPrune removes expired delivered/abandoned rows and trims excess rows past authority.ObligationMaxRows (delivered, then abandoned, then oldest).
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

// obligChange executes a statement inside the write transaction and reports whether exactly one row changed.
func obligChange(ctx context.Context, tx *sql.Tx, query string, args ...any) (bool, error) {
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return false, err
	}
	return asyncChanged(result)
}

// obligAbandoned logs rows abandoned during a sweep after the transaction commits.
func obligAbandoned(rows []obligRow) {
	for _, r := range rows {
		log.Warn().Str("obligation", r.obligation.ID).Str("platform", r.obligation.Platform).Str("profile", r.obligation.Profile).
			Int("attempts", r.attempts).
			Msg("Pending chat reply exceeded max attempts or age and was abandoned")
	}
}

// write runs fn inside a write transaction bounded by authority.LedgerPatience.
func (d deliveries) write(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return d.s.writeWithin(ctx, authority.LedgerPatience, fn)
}

// read runs fn on a store reader within authority.LedgerPatience, retrying on disk I/O errors.
func (d deliveries) read(ctx context.Context, fn func(q querier) error) error {
	return d.s.readWithin(ctx, authority.LedgerPatience, fn)
}

// Record inserts a pending obligation owned by this process and prunes the table, validating inputs and process identity beforehand.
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
			// Replaced rows may have future timestamps; ensure updated_at still advances for Retry.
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

// RecordCrashLeft records an unowned attempting reply saved by a stopped process unless a matching ID or recent entry at or after since exists.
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

// MarkAttempting sets an obligation to attempting, clears its error, and updates its timestamp.
func (d deliveries) MarkAttempting(ctx context.Context, id string) error {
	return d.mark(ctx, id, authority.ObligationAttempting, "")
}

// MarkDelivered sets an obligation to delivered, clears its error, and updates its timestamp.
func (d deliveries) MarkDelivered(ctx context.Context, id string) error {
	return d.mark(ctx, id, authority.ObligationDelivered, "")
}

// MarkFailed sets an obligation to failed with its error message and updates its timestamp.
func (d deliveries) MarkFailed(ctx context.Context, id, failure string) error {
	return d.mark(ctx, id, authority.ObligationFailed, failure)
}

// mark updates an obligation's state and error message (storing NULL when empty), validating id before writing.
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

// ReleaseRuntimeClaim returns an attempting row owned by this process to failed, decrementing its attempts (minimum zero).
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

// Owners returns sorted distinct owners across pending obligations ("" for unowned rows).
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

// Recover sweeps pending obligations belonging to gone owners, abandoning spent rows, adopting flood-waited rows, and claiming ready ones.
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
			// Rows owned by this process or an owner not marked gone belong to a live process.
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
			// Skip claiming rows we cannot dispatch so we do not waste an attempt.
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

// recoverRow claims or adopts a non-spent obligation from a gone owner if its owner has not changed since the read.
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
	// Claiming transitions pending or failed rows to attempting, clearing expired flood errors.
	took, err := obligChange(ctx, tx, `UPDATE delivery_obligations SET owner = ?, state = 'attempting', attempts = attempts + 1,
		last_error = CASE WHEN ? THEN NULL ELSE last_error END, `+obligStamp+` WHERE obligation_id = ? AND COALESCE(owner, '') = ?`,
		self, boolInt(flood), seconds(when), r.obligation.ID, r.owner)
	// A pending row with zero attempts was never sent, so omit any reconnect marker.
	return r.claimed(r.state != authority.ObligationPending || r.attempts > 0, false, flood), took, err
}

// RetryCandidates returns failed obligations owned by this process for the given platform and profile, oldest first.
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

// Retry sweeps due failed obligations for one platform connection, abandoning spent rows and claiming ready ones with reconnect markers.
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
			// Only this process and platform connection may retry the row.
			if !ok || r.owner != self || r.obligation.Profile != expected {
				continue
			}
			// Skip rows modified since RetryCandidates; the next scan will re-evaluate them.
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
			// Clear prior error when claiming a new send attempt.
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

// Failed returns failed obligations owned by this process, oldest first.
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
