package sessions

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/memlock"
)

// coordination implements compression locks, turn leases, chat hygiene streaks, handoffs, and async delegation tracking.
type coordination struct{ s *store }

// earnsClaims marks *store as implementing the Claims capability.
func (*store) earnsClaims() {}

// leaseKey resolves the turn-lease conversation key for a session ID (taking session ID twice).
// Compression segments share their original conversation_id; branches, subagents, and forks use their own.
const leaseKey = `COALESCE((SELECT COALESCE(NULLIF(conversation_id, ''), id) FROM sessions WHERE id = ?), ?)`

// lockExpired reports whether a compression lock has passed its expiry time (strict inequality keeps exact-expiry locks valid).
func lockExpired(until, at float64) bool { return until < at }

// leaseExpired reports whether a turn lease has reached or passed its expiry time.
func leaseExpired(until, at float64) bool { return until <= at }

// TryCompressionLock attempts to acquire the session compression lock for holder until ttl from now.
// Expired or dead-process locks are reclaimed before inserting; holding a live lock preserves its existing expiry.
func (c coordination) TryCompressionLock(ctx context.Context, session, holder string, ttl time.Duration) (bool, error) {
	if session == "" {
		return false, nil
	}
	s := c.s
	at := now()
	judge := s.judge().ahead(ctx, `SELECT holder FROM compression_locks WHERE session_id = ? AND expires_at >= ?`, session, at)
	var claim leaseClaim
	err := s.write(ctx, func(tx *sql.Tx) error {
		var err error
		claim, err = claimLease(ctx, tx, "compression_locks", "session_id", session, holder, at, at+ttl.Seconds(),
			func(held string, until float64) bool { return lockExpired(until, at) || judge.dead(held) })
		return err
	})
	if err != nil {
		return false, lockFailure(ctx, "acquire", session, err)
	}
	if claim.reclaimed {
		log.Warn().Str("session", session).Str("holder", claim.was).Msg("Reclaimed expired or dead-process compression lock")
	}
	return claim.won, nil
}

// RefreshCompressionLock extends the session compression lock expiry to ttl from now while owned by holder, even if already expired.
func (c coordination) RefreshCompressionLock(ctx context.Context, session, holder string, ttl time.Duration) (bool, error) {
	if session == "" || holder == "" {
		return false, nil
	}
	expires := now() + ttl.Seconds()
	var refreshed bool
	err := c.s.write(ctx, func(tx *sql.Tx) error {
		var err error
		refreshed, err = anyChanged(tx.ExecContext(ctx, `UPDATE compression_locks SET expires_at = ? WHERE session_id = ? AND holder = ?`,
			expires, session, holder))
		return err
	})
	if err != nil {
		return false, lockFailure(ctx, "refresh", session, err)
	}
	return refreshed, nil
}

// ReleaseCompressionLock deletes the session compression lock if owned by holder.
func (c coordination) ReleaseCompressionLock(ctx context.Context, session, holder string) error {
	if session == "" {
		return nil
	}
	err := c.s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM compression_locks WHERE session_id = ? AND holder = ?`, session, holder)
		return err
	})
	if err != nil {
		return lockFailure(ctx, "release", session, err)
	}
	return nil
}

// CompressionLockHolder returns the current non-expired compression lock holder for session, or "" if unlocked.
func (c coordination) CompressionLockHolder(ctx context.Context, session string) (string, error) {
	if session == "" {
		return "", nil
	}
	s := c.s
	db, done, err := s.read(ctx)
	if err != nil {
		return "", err
	}
	defer done()
	var holder string
	var expires float64
	err = db.QueryRowContext(ctx, `SELECT holder, expires_at FROM compression_locks WHERE session_id = ?`, session).Scan(&holder, &expires)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", nil
	case err != nil:
		return "", translate(s.currentPath(), err)
	case lockExpired(expires, now()):
		return "", nil
	}
	return holder, nil
}

// TryTurnLease attempts to acquire the conversation turn lease for holder using at least authority.TurnLeaseMinTTL.
// It sweeps leases expired past authority.TurnLeaseSweepGrace, reclaims expired or dead-process leases on the target conversation, and
// returns fault.ErrContention if waiting exceeds patience.
func (c coordination) TryTurnLease(ctx context.Context, session, holder string, ttl, patience time.Duration) (bool, error) {
	if session == "" || holder == "" {
		return false, nil
	}
	s := c.s
	at := now()
	expires := at + max(ttl, authority.TurnLeaseMinTTL).Seconds()
	judge := s.judge().ahead(ctx, `SELECT holder FROM session_turn_leases WHERE conversation_id = `+leaseKey+` AND expires_at > ?`,
		session, session, at)
	var claim leaseClaim
	err := s.writeWithin(ctx, leasePatience(patience), func(tx *sql.Tx) error {
		// Retain recently expired leases briefly so live holders with stalled refreshes can renew before eviction.
		if _, err := tx.ExecContext(ctx, `DELETE FROM session_turn_leases WHERE expires_at < ?`,
			at-authority.TurnLeaseSweepGrace.Seconds()); err != nil {
			return err
		}
		var conversation string
		if err := tx.QueryRowContext(ctx, `SELECT `+leaseKey, session, session).Scan(&conversation); err != nil {
			return err
		}
		var err error
		claim, err = claimLease(ctx, tx, "session_turn_leases", "conversation_id", conversation, holder, at, expires,
			func(held string, until float64) bool { return leaseExpired(until, at) || judge.dead(held) })
		return err
	})
	if err != nil {
		return false, err
	}
	if claim.reclaimed {
		log.Debug().Str("session", session).Str("holder", claim.was).Msg("Reclaimed expired or dead-process turn lease")
	}
	return claim.won, nil
}

// RefreshTurnLease extends the conversation turn lease expiry to ttl (at least authority.TurnLeaseMinTTL) while owned by holder.
func (c coordination) RefreshTurnLease(ctx context.Context, session, holder string, ttl, patience time.Duration) (bool, error) {
	if session == "" || holder == "" {
		return false, nil
	}
	expires := now() + max(ttl, authority.TurnLeaseMinTTL).Seconds()
	var refreshed bool
	err := c.s.writeWithin(ctx, leasePatience(patience), func(tx *sql.Tx) error {
		var err error
		refreshed, err = anyChanged(tx.ExecContext(ctx, `UPDATE session_turn_leases SET expires_at = ? WHERE conversation_id = `+leaseKey+
			` AND holder = ?`, expires, session, session, holder))
		return err
	})
	if err != nil {
		return false, err
	}
	return refreshed, nil
}

// ReleaseTurnLease deletes the conversation turn lease while owned by holder.
func (c coordination) ReleaseTurnLease(ctx context.Context, session, holder string) error {
	if session == "" || holder == "" {
		return nil
	}
	return c.s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM session_turn_leases WHERE conversation_id = `+leaseKey+` AND holder = ?`, session, session,
			holder)
		return err
	})
}

// TurnLeaseExpiry returns the committed expiry time of holder's lease on session's conversation, or zero if missing.
func (c coordination) TurnLeaseExpiry(ctx context.Context, session, holder string) (time.Time, error) {
	if session == "" || holder == "" {
		return time.Time{}, nil
	}
	s := c.s
	db, done, err := s.read(ctx)
	if err != nil {
		return time.Time{}, err
	}
	defer done()
	var expires float64
	err = db.QueryRowContext(ctx, `SELECT expires_at FROM session_turn_leases WHERE conversation_id = `+leaseKey+` AND holder = ?`, session,
		session, holder).Scan(&expires)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return time.Time{}, nil
	case err != nil:
		return time.Time{}, translate(s.currentPath(), err)
	}
	return fromSeconds(expires), nil
}

// ActiveTurnLeases returns conversation IDs with non-expired leases held by live processes, optionally filtered by profile.
// On read errors it logs a warning and returns nil.
func (c coordination) ActiveTurnLeases(ctx context.Context, profile string) []string {
	s := c.s
	leases, err := s.unexpiredLeases(ctx, profile)
	if err != nil {
		log.Warn().Err(err).Str("profile", profile).Msg("Failed to read active turn leases")
		return nil
	}
	judge := s.judge()
	var active []string
	for _, lease := range leases {
		if !judge.dead(lease.holder) {
			active = append(active, lease.conversation)
		}
	}
	return active
}

// heldLease pairs a lease conversation ID with its holder before process-liveness checks.
type heldLease struct {
	conversation string
	holder       string
}

// unexpiredLeases returns unexpired turn leases, checking process liveness only after closing the read transaction.
func (s *store) unexpiredLeases(ctx context.Context, profile string) ([]heldLease, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	query := `SELECT conversation_id, holder FROM session_turn_leases l WHERE expires_at > ? AND conversation_id <> ''`
	args := []any{now()}
	if profile != "" {
		// Match sessions keyed by conversation_id or by their own id when conversation_id is empty (see leaseKey).
		query += ` AND (EXISTS (SELECT 1 FROM sessions WHERE conversation_id = l.conversation_id AND profile = ?)
			OR EXISTS (SELECT 1 FROM sessions WHERE id = l.conversation_id AND conversation_id = '' AND profile = ?))`
		args = append(args, profile, profile)
	}
	path := s.currentPath()
	rows, err := db.QueryContext(ctx, query+` ORDER BY conversation_id`, args...)
	if err != nil {
		return nil, translate(path, err)
	}
	defer rows.Close()
	var leases []heldLease
	for rows.Next() {
		var lease heldLease
		if err := rows.Scan(&lease.conversation, &lease.holder); err != nil {
			return nil, translate(path, err)
		}
		leases = append(leases, lease)
	}
	if err := rows.Err(); err != nil {
		return nil, translate(path, err)
	}
	return leases, nil
}

// leasePatience resolves the SQLite write timeout, mapping negative values (including authority.StorePatience) to writePatience.
func leasePatience(patience time.Duration) time.Duration {
	if patience < 0 {
		return writePatience
	}
	return patience
}

// lockFailure handles a failed compression lock write: fault.ErrReplaced, context errors, and *memlock.UnderLock propagate; other errors
// log a warning and return nil so callers back off cleanly.
func lockFailure(ctx context.Context, action, session string, err error) error {
	switch {
	case errors.Is(err, fault.ErrReplaced):
		return err
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.As(err, new(*memlock.UnderLock)):
		return err
	}
	log.Warn().Err(err).Str("session", session).Msg("Failed to " + action + " compression lock in session database")
	return nil
}

// leaseClaim records whether the caller owns the lock/lease row and whether an existing stale row was reclaimed.
type leaseClaim struct {
	won       bool
	reclaimed bool
	was       string
}

// claimLease atomically reclaims any stale row for key, inserts holder if vacant, and re-reads the winning holder.
func claimLease(ctx context.Context, tx *sql.Tx, table, column, key, holder string, at, expires float64,
	stale func(held string, until float64) bool) (leaseClaim, error) {
	var claim leaseClaim
	var held string
	var until float64
	err := tx.QueryRowContext(ctx, `SELECT holder, expires_at FROM `+table+` WHERE `+column+` = ?`, key).Scan(&held, &until)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return claim, err
	case stale(held, until):
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE `+column+` = ? AND holder = ?`, key, held); err != nil {
			return claim, err
		}
		claim.reclaimed, claim.was = true, held
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO `+table+` (`+column+`, holder, acquired_at, expires_at) VALUES (?, ?, ?, ?)`,
		key, holder, at, expires); err != nil {
		return claim, err
	}
	var owner string
	switch err := tx.QueryRowContext(ctx, `SELECT holder FROM `+table+` WHERE `+column+` = ?`, key).Scan(&owner); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return claim, err
	default:
		claim.won = owner == holder
	}
	return claim, nil
}

// anyChanged reports whether result affected at least one row.
func anyChanged(result sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

// holderJudge caches process-liveness lookups for lock/lease holders during a write transaction.
// Only holders formatted by authority.LeaseHolder are checked against OS processes; other formats rely solely on expiry.
type holderJudge struct {
	s     *store
	ended map[string]bool
}

func (s *store) judge() *holderJudge {
	return &holderJudge{s: s, ended: map[string]bool{}}
}

// ahead pre-populates process-liveness status for candidate holders before acquiring the write lock.
func (j *holderJudge) ahead(ctx context.Context, query string, args ...any) *holderJudge {
	db, done, err := j.s.read(ctx)
	if err != nil {
		return j
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		done()
		return j
	}
	holders, err := collect(rows)
	done()
	if err != nil {
		return j
	}
	for _, holder := range holders {
		j.dead(holder)
	}
	return j
}

// dead reports whether holder identifies a process that is no longer running.
func (j *holderJudge) dead(holder string) bool {
	key, ok := authority.HolderProcess(holder)
	if !ok {
		return false
	}
	ended, judged := j.ended[key]
	if !judged {
		ended = !j.s.alive(key)
		j.ended[key] = ended
	}
	return ended
}
