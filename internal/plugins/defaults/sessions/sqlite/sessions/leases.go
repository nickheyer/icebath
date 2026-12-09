package sessions

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/memlock"
)

// coordination is the facet for the work that the processes sharing the store coordinate through it: the compression lock of each
// session and the turn lease of each conversation (this file), the failure streaks of the chat cleanup (hygiene.go), the handoffs of
// sessions to chat apps (handoffs.go) and the background delegation ledger (delegations.go)
type coordination struct{ s *store }

// earnsClaims gives the store the Claims capability, because locks and leases are taken inside one transaction
func (*store) earnsClaims() {}

// leaseKey is the SQL for the conversation that keys the turn lease of a session, given the session id twice: the conversation id of the
// session, or the session id itself when the session has no conversation id or does not exist. Every segment a compression continues
// keeps the conversation id of the first one, while a branch, a subagent and a fork start their own, so a turn in one segment of a
// conversation waits for a turn in any other segment of it and for no other turn
const leaseKey = `COALESCE((SELECT COALESCE(NULLIF(conversation_id, ''), id) FROM sessions WHERE id = ?), ?)`

// lockExpired reports whether a compression lock that lasts until the time given has expired at the time at: only once at is past it,
// so at the instant it expires the lock still names its holder and no other holder takes it
func lockExpired(until, at float64) bool { return until < at }

// leaseExpired reports whether a turn lease that lasts until the time given has expired at the time at: from the instant it expires,
// so another holder takes it at that instant
func leaseExpired(until, at float64) bool { return until <= at }

// TryCompressionLock takes the compression lock on the session for holder until ttl from now, in one write. A lock that expired before
// now, or whose holder names a process that has ended, is deleted first, and the log names it. It answers whether the lock names holder
// after the write, and a holder that holds the live lock already keeps the expiry it had. An empty session answers false with no write,
// and an empty holder is taken like any other. A failed write answers what lockFailure answers.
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
		return false, lockFailure(ctx, "taken", session, err)
	}
	if claim.reclaimed {
		log.Warn().Str("session", session).Str("holder", claim.was).Msg("A compression lock that had expired or whose process had " +
			"stopped was reclaimed")
	}
	return claim.won, nil
}

// RefreshCompressionLock sets the expiry of the session's lock to ttl from now while the lock names holder, expired or not, and answers
// whether it did. The holder alone decides, so a holder whose refresh stalled past the expiry revives its lock while no one took it. An
// empty session or holder answers false with no write. A failed write answers what lockFailure answers.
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
		return false, lockFailure(ctx, "refreshed", session, err)
	}
	return refreshed, nil
}

// ReleaseCompressionLock deletes the session's lock while it names holder. A lock that is gone or names another holder stays as it is,
// and an empty session writes nothing. A failed write answers what lockFailure answers.
func (c coordination) ReleaseCompressionLock(ctx context.Context, session, holder string) error {
	if session == "" {
		return nil
	}
	err := c.s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM compression_locks WHERE session_id = ? AND holder = ?`, session, holder)
		return err
	})
	if err != nil {
		return lockFailure(ctx, "released", session, err)
	}
	return nil
}

// CompressionLockHolder returns the holder of the session's lock while the lock has not expired, a lock that expires at this moment
// included, and an empty string when there is no such lock. The expiry is judged by lockExpired, the rule a take judges it by. An
// empty session answers an empty string without a read. A failed read returns its error and never reads as no holder.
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
		return "", translate(s.path, err)
	case lockExpired(expires, now()):
		return "", nil
	}
	return holder, nil
}

// TryTurnLease takes the turn lease on the conversation of the session for holder until ttl from now, ttl being at least
// authority.TurnLeaseMinTTL, in one write. The write deletes every lease that expired more than authority.TurnLeaseSweepGrace ago, reads
// the conversation of the session (leaseKey), deletes a lease on it that expired at or before now or whose holder names a process that
// has ended, and inserts the lease for holder. It answers whether the lease names holder after the write, and a holder that holds the
// live lease already keeps the expiry it had. An empty session or holder answers false with no write. The write waits for the store as
// leasePatience gives, and a write that waited past it returns the store's error of kind fault.ErrContention.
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
		// A holder that stopped without its release leaves its lease behind, and nothing else comes back to a conversation no one
		// resumes. The grace keeps the leases that expired lately, which a live holder whose refresh stalled can still revive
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
		log.Debug().Str("session", session).Str("holder", claim.was).Msg("A turn lease that had expired or whose process had stopped " +
			"was taken over")
	}
	return claim.won, nil
}

// RefreshTurnLease sets the expiry of the lease on the conversation of the session to ttl from now, ttl being at least
// authority.TurnLeaseMinTTL, while the lease names holder, expired or not, and answers whether it did. The expiry is taken before the
// write waits for the store, so it is never earlier than a time the caller read before the call. An empty session or holder answers
// false with no write. The write waits for the store as leasePatience gives.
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

// ReleaseTurnLease deletes the lease on the conversation of the session while it names holder, expired or not. A lease that is gone or
// names another holder stays as it is, and an empty session or holder writes nothing.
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

// TurnLeaseExpiry returns the committed expiry of the lease that holder has on the conversation of the session, expired or not, and the
// zero time when holder has no lease there. An empty session or holder answers the zero time without a read.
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
		return time.Time{}, translate(s.path, err)
	}
	return fromSeconds(expires), nil
}

// ActiveTurnLeases returns the conversations with a lease that has not expired and whose holder's process still runs, in the order of
// their ids. With a profile it returns only the conversations that a session of the profile is keyed on. A failed read is logged and
// answers no conversation.
func (c coordination) ActiveTurnLeases(ctx context.Context, profile string) []string {
	s := c.s
	leases, err := s.unexpiredLeases(ctx, profile)
	if err != nil {
		log.Warn().Err(err).Str("profile", profile).Msg("The active turn leases could not be read, so none are reported")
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

// heldLease is a turn lease as unexpiredLeases reads it: its conversation and its holder
type heldLease struct {
	conversation string
	holder       string
}

// unexpiredLeases reads the turn leases that have not expired, of the conversations a session of the profile is keyed on when profile is
// not empty, in the order of their conversation ids. Their holders are judged after the read is over, so no file of the process list is
// read while the read holds the store
func (s *store) unexpiredLeases(ctx context.Context, profile string) ([]heldLease, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	query := `SELECT conversation_id, holder FROM session_turn_leases l WHERE expires_at > ? AND conversation_id <> ''`
	args := []any{now()}
	if profile != "" {
		// A session is keyed on its conversation id, or on its own id when it has none (leaseKey)
		query += ` AND (EXISTS (SELECT 1 FROM sessions WHERE conversation_id = l.conversation_id AND profile = ?)
			OR EXISTS (SELECT 1 FROM sessions WHERE id = l.conversation_id AND conversation_id = '' AND profile = ?))`
		args = append(args, profile, profile)
	}
	rows, err := db.QueryContext(ctx, query+` ORDER BY conversation_id`, args...)
	if err != nil {
		return nil, translate(s.path, err)
	}
	defer rows.Close()
	var leases []heldLease
	for rows.Next() {
		var lease heldLease
		if err := rows.Scan(&lease.conversation, &lease.holder); err != nil {
			return nil, translate(s.path, err)
		}
		leases = append(leases, lease)
	}
	if err := rows.Err(); err != nil {
		return nil, translate(s.path, err)
	}
	return leases, nil
}

// leasePatience returns how long a turn lease write waits for the store: the store's usual write patience for authority.StorePatience
// and for any other patience below zero, and the patience itself otherwise, where zero is one try that waits for no other writer
func leasePatience(patience time.Duration) time.Duration {
	if patience < 0 {
		return writePatience
	}
	return patience
}

// lockFailure answers a compression lock write that failed with err. The error of a store whose file was replaced goes back to the
// caller, so the caller opens the store again, and so do the end of ctx and the refusal of a write made while the caller holds a
// memory lock, because neither is a failure of the store: the first is the caller's own end, and the second is a fault in the caller
// that its tests must see. Every other failure is logged and answers nil, and the caller then skips or ends its summary as it does while
// another process holds the lock
func lockFailure(ctx context.Context, done, session string, err error) error {
	switch {
	case errors.Is(err, fault.ErrReplaced):
		return err
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.As(err, new(*memlock.UnderLock)):
		return err
	}
	log.Warn().Err(err).Str("session", session).Msg("A compression lock could not be " + done + ", because the session database failed")
	return nil
}

// leaseClaim is what claimLease found: whether the row names the holder after the claim, and the stale row it deleted first
type leaseClaim struct {
	won bool
	// reclaimed is set when the claim deleted a stale row, and was is the holder that row named
	reclaimed bool
	was       string
}

// claimLease takes the lock or lease on key for holder inside the write tx, in the table whose rows the column keys, from at until
// expires. A row that stale judges stale, given its holder and expiry, is deleted first by its key and its holder. The row for holder is
// then inserted unless the key has a row, and the row is read again, because an insert that a row made the store ignore tells nothing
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

// anyChanged reports whether the statement that gave result changed a row, and passes on the error of the statement
func anyChanged(result sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

// holderJudge tells which lock and lease holders name a process that has ended, and keeps each answer by process key, so one verb asks
// the process list once for each process. A holder names a process only in the form authority.LeaseHolder makes
// (authority.HolderProcess), and then it is dead once that process no longer runs. A holder in any other form is never dead: it waits for
// its expiry, because no process can be asked about it
type holderJudge struct {
	s *store
	// ended has the answer for each process key judged so far, true for a process that no longer runs
	ended map[string]bool
}

// judge returns a holder judge that has judged no holder yet
func (s *store) judge() *holderJudge {
	return &holderJudge{s: s, ended: map[string]bool{}}
}

// ahead judges the holders the query reads, before the write that meets them begins, and returns the judge. Whether a process runs is
// read from its files in the process list, and the write then finds those answers kept and reads no such file while it holds the write
// lock. A holder the write meets that the query did not read, because another writer came in between, is judged inside the write. A
// failed read judges nothing ahead, and the write reports the failure of the store if it has one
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
	met, err := collect(rows)
	done()
	if err != nil {
		return j
	}
	for _, holder := range met {
		j.dead(holder)
	}
	return j
}

// dead reports whether holder names a process that no longer runs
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
