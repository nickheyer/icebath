package sessions

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// RequestHandoff queues a handoff to platform when no handoff is pending or running, returning false if missing or already active.
// When settled is true, requireSettled runs first in the same transaction. Live foreign ownership returns *sessions.Elsewhere.
func (c coordination) RequestHandoff(ctx context.Context, session, platform string, settled bool) (bool, error) {
	s := c.s
	requested := false
	err := s.write(ctx, func(tx *sql.Tx) error {
		requested = false
		if settled {
			if err := s.requireSettled(ctx, tx, session); err != nil {
				return err
			}
		}
		var found int
		switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, session).Scan(&found); {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		if err := s.check(ctx, tx, session, false); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE sessions SET handoff_state = 'pending', handoff_platform = ?, handoff_error = NULL,
			handoff_claimer = NULL WHERE id = ? AND (handoff_state IS NULL OR handoff_state IN ('completed', 'failed'))`, platform, session)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		requested = n > 0
		return err
	})
	if err != nil {
		return false, err
	}
	if requested {
		s.changed(session)
	}
	return requested, nil
}

// CheckHandoffSettled verifies in a write transaction that no active work, lock, or lease remains in session's runtime lineage,
// pruning expired or dead-process locks and leases if settled.
func (c coordination) CheckHandoffSettled(ctx context.Context, session string) error {
	s := c.s
	return s.write(ctx, func(tx *sql.Tx) error { return s.requireSettled(ctx, tx, session) })
}

// ClaimHandoff atomically transitions a pending handoff to running for this process and reports whether it succeeded.
func (c coordination) ClaimHandoff(ctx context.Context, session string) (bool, error) {
	s := c.s
	self := s.self()
	if self == "" {
		return false, sessions.ErrNoProcess
	}
	claimed := false
	err := s.write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE sessions SET handoff_state = 'running', handoff_claimer = ?
			WHERE id = ? AND handoff_state = 'pending'`, self, session)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		claimed = n > 0
		return err
	})
	if err != nil {
		return false, err
	}
	if claimed {
		s.changed(session)
	}
	return claimed, nil
}

// ClaimHandoffs claims all pending handoffs in profile targeting platform where the owner is not another live process, ordered oldest first.
func (c coordination) ClaimHandoffs(ctx context.Context, profile, platform string) ([]string, error) {
	s := c.s
	self := s.self()
	if self == "" {
		return nil, sessions.ErrNoProcess
	}
	var claimed []string
	err := s.write(ctx, func(tx *sql.Tx) error {
		claimed = nil
		rows, err := tx.QueryContext(ctx, `SELECT id, owner FROM sessions WHERE handoff_state = 'pending' AND handoff_platform = ? AND profile = ?
			ORDER BY started_at, id`, platform, profile)
		if err != nil {
			return err
		}
		type waiting struct{ id, owner string }
		var found []waiting
		for rows.Next() {
			var w waiting
			if err := rows.Scan(&w.id, &w.owner); err != nil {
				rows.Close()
				return err
			}
			found = append(found, w)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, w := range found {
			if w.owner != "" && w.owner != self && s.alive(w.owner) {
				continue
			}
			claimed = append(claimed, w.id)
		}
		for _, chunk := range chunks(claimed) {
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET handoff_state = 'running', handoff_claimer = ?
				WHERE handoff_state = 'pending' AND id IN (`+marks(len(chunk))+`)`, append([]any{self}, strings2any(chunk)...)...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(claimed) > 0 {
		s.changed(claimed...)
	}
	return claimed, nil
}

// CompleteHandoff marks the session's handoff as completed and clears any stored error.
func (c coordination) CompleteHandoff(ctx context.Context, session string) error {
	s := c.s
	completed := false
	err := s.write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE sessions SET handoff_state = 'completed', handoff_error = NULL WHERE id = ?`, session)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		completed = n > 0
		return err
	})
	if err == nil && completed {
		s.changed(session)
	}
	return err
}

// FailHandoff marks the session's handoff as failed with a truncated error message, optionally restricted to states in only.
func (c coordination) FailHandoff(ctx context.Context, session, failure string, only []authority.HandoffStatus) (bool, error) {
	s := c.s
	query, args := `UPDATE sessions SET handoff_state = 'failed', handoff_error = ? WHERE id = ?`, []any{authority.HandoffError(failure), session}
	if len(only) > 0 {
		for _, state := range only {
			if err := state.Check("only"); err != nil {
				return false, err
			}
			args = append(args, string(state))
		}
		query += ` AND handoff_state IN (` + marks(len(only)) + `)`
	}
	failed := false
	err := s.write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		failed = n > 0
		return err
	})
	if err != nil {
		return false, err
	}
	if failed {
		s.changed(session)
	}
	return failed, nil
}

// ReturnHandoff returns a running handoff to pending and clears its claimer so it can be claimed again.
func (c coordination) ReturnHandoff(ctx context.Context, session string) error {
	s := c.s
	returned := false
	err := s.write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE sessions SET handoff_state = 'pending', handoff_claimer = NULL
			WHERE id = ? AND handoff_state = 'running'`, session)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		returned = n > 0
		return err
	})
	if err == nil && returned {
		s.changed(session)
	}
	return err
}

// claimedHandoff pairs a running handoff session ID with its claimer process key.
type claimedHandoff struct {
	session, claimer string
}

// ReclaimHandoffs resolves running handoffs when the claimer process is no longer alive: sessions without a route or peer return to pending,
// while sessions with a route or peer are marked failed with failure.
func (c coordination) ReclaimHandoffs(ctx context.Context, profile, platform, failure string) authority.HandoffReclaim {
	s := c.s
	running, err := s.runningHandoffs(ctx, profile, platform)
	if err != nil {
		log.Warn().Err(err).Str("profile", profile).Str("platform", platform).
			Msg("Could not read running handoffs from exited processes, leaving handoff states unchanged")
		return authority.HandoffReclaim{}
	}
	gone := slices.DeleteFunc(running, func(h claimedHandoff) bool { return s.alive(h.claimer) })
	if len(gone) == 0 {
		return authority.HandoffReclaim{}
	}
	failed := authority.HandoffError(failure)
	var out authority.HandoffReclaim
	err = s.write(ctx, func(tx *sql.Tx) error {
		out = authority.HandoffReclaim{}
		for _, h := range gone {
			var moved bool
			err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM gateway_routing WHERE json_extract(entry_json, '$.session_id') = ?)
				OR COALESCE(session_key, '') <> '' OR COALESCE(chat_id, '') <> '' FROM sessions
				WHERE id = ? AND handoff_state = 'running' AND COALESCE(handoff_claimer, '') = ?`, h.session, h.session, h.claimer).Scan(&moved)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				continue
			case err != nil:
				return err
			case moved:
				if _, err := tx.ExecContext(ctx, `UPDATE sessions SET handoff_state = 'failed', handoff_error = ? WHERE id = ?`, failed,
					h.session); err != nil {
					return err
				}
				out.Failed = append(out.Failed, h.session)
			default:
				if _, err := tx.ExecContext(ctx, `UPDATE sessions SET handoff_state = 'pending', handoff_claimer = NULL WHERE id = ?`,
					h.session); err != nil {
					return err
				}
				out.Requeued = append(out.Requeued, h.session)
			}
		}
		return nil
	})
	if err != nil {
		log.Warn().Err(err).Str("profile", profile).Str("platform", platform).
			Msg("Could not reclaim running handoffs from exited processes, leaving handoff states unchanged")
		return authority.HandoffReclaim{}
	}
	if settledIDs := slices.Concat(out.Requeued, out.Failed); len(settledIDs) > 0 {
		s.changed(settledIDs...)
	}
	return out
}

// runningHandoffs returns running handoffs for profile and platform with their claimers, ordered oldest first.
func (s *store) runningHandoffs(ctx context.Context, profile, platform string) ([]claimedHandoff, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT id, COALESCE(handoff_claimer, '') FROM sessions WHERE handoff_state = 'running' AND handoff_platform = ?
		AND profile = ? ORDER BY started_at, id`, platform, profile)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []claimedHandoff
	for rows.Next() {
		var h claimedHandoff
		if err := rows.Scan(&h.session, &h.claimer); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// Handoff returns the session's handoff state, or nil if missing, unset, or unrecognized.
func (c coordination) Handoff(ctx context.Context, session string) *authority.HandoffState {
	db, done, err := c.s.read(ctx)
	if err != nil {
		log.Warn().Err(err).Str("session", session).Msg("Failed to read session handoff state")
		return nil
	}
	defer done()
	var state, platform, failure sql.NullString
	err = db.QueryRowContext(ctx, `SELECT handoff_state, handoff_platform, handoff_error FROM sessions WHERE id = ?`, session).
		Scan(&state, &platform, &failure)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		log.Warn().Err(err).Str("session", session).Msg("Failed to read session handoff state")
		return nil
	case !state.Valid:
		return nil
	}
	status := authority.HandoffStatus(state.String)
	if !status.Valid() {
		log.Warn().Str("session", session).Str("state", state.String).
			Msg("Ignoring unrecognized handoff state in session row")
		return nil
	}
	return &authority.HandoffState{State: status, Platform: platform.String, Error: failure.String}
}

// PendingHandoffs returns sessions waiting for a handoff in profile (or all profiles if empty), ordered oldest first.
func (c coordination) PendingHandoffs(ctx context.Context, profile string) []authority.PendingHandoff {
	db, done, err := c.s.read(ctx)
	if err != nil {
		log.Warn().Err(err).Str("profile", profile).Msg("Failed to read pending handoffs")
		return nil
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT id, COALESCE(handoff_platform, ''), COALESCE(title, ''), started_at FROM sessions
		WHERE handoff_state = 'pending' AND (? = '' OR profile = ?) ORDER BY started_at, id`, profile, profile)
	if err != nil {
		log.Warn().Err(err).Str("profile", profile).Msg("Failed to read pending handoffs")
		return nil
	}
	defer rows.Close()
	var out []authority.PendingHandoff
	for rows.Next() {
		var pending authority.PendingHandoff
		var started float64
		if err := rows.Scan(&pending.Session, &pending.Platform, &pending.Title, &started); err != nil {
			log.Warn().Err(err).Str("profile", profile).Msg("Failed to read pending handoffs")
			return nil
		}
		pending.Started = fromSeconds(started)
		out = append(out, pending)
	}
	if err := rows.Err(); err != nil {
		log.Warn().Err(err).Str("profile", profile).Msg("Failed to read pending handoffs")
		return nil
	}
	return out
}

// HasPendingHandoffs reports whether any session in profile (or any profile if empty) has a pending handoff.
func (c coordination) HasPendingHandoffs(ctx context.Context, profile string) (bool, error) {
	db, done, err := c.s.read(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	var found int
	err = db.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE handoff_state = 'pending' AND (? = '' OR profile = ?) LIMIT 1`, profile, profile).
		Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// requireSettled refuses with *fault.HandoffUnsettled if any session in the runtime lineage has active work, unknown outcomes, or live locks.
func (s *store) requireSettled(ctx context.Context, tx *sql.Tx, session string) error {
	lineage, err := runtimeLineage(ctx, tx, session)
	if err != nil {
		return err
	}
	for _, id := range lineageIDs(lineage) {
		statuses, err := liveWork(ctx, tx, id, true)
		if err != nil {
			return err
		}
		switch {
		case slices.Contains(statuses, "unknown"):
			return &fault.HandoffUnsettled{Reason: fault.ReasonUnknownExecution}
		case len(statuses) > 0:
			return &fault.HandoffUnsettled{Reason: fault.ReasonSessionBusy}
		}
		held, err := s.handoffHeld(ctx, tx, id)
		if err != nil {
			return err
		}
		if held {
			return &fault.HandoffUnsettled{Reason: fault.ReasonSessionBusy}
		}
	}
	return nil
}

// handoffHeld reports whether session has a live compression lock or its conversation has a live turn lease, pruning stale locks and leases.
func (s *store) handoffHeld(ctx context.Context, tx *sql.Tx, session string) (bool, error) {
	key := session
	var ended sql.NullFloat64
	var reason sql.NullString
	switch err := tx.QueryRowContext(ctx, `SELECT ended_at, end_reason, COALESCE(NULLIF(conversation_id, ''), id) FROM sessions WHERE id = ?`,
		session).Scan(&ended, &reason, &key); {
	case errors.Is(err, sql.ErrNoRows):
		key = session
	case err != nil:
		return false, err
	case ended.Valid && reason.String == sessions.EndCompression:
		return false, nil
	}
	if held, err := s.liveHold(ctx, tx, "compression_locks", "session_id", session); err != nil || held {
		return held, err
	}
	return s.liveHold(ctx, tx, "session_turn_leases", "conversation_id", key)
}
