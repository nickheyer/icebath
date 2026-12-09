package sessions

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// RequestHandoff sets the session to wait for a handoff to the chat app named platform, with no error and no claimer, while no handoff
// is in flight. It answers false for a handoff in flight and for a session that does not exist. With settled, the settled check runs
// first in the same write and its refusal leaves every column as it was, a failed handoff's error included. A session that another live
// process runs is refused with *sessions.Elsewhere, the way every other write to it is, and a session whose owner stopped is released
// first.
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

// CheckHandoffSettled refuses with *fault.HandoffUnsettled while durable work owns the runtime lineage of the session. It runs in a write
// so it reads what the writer sees. A check that passes deletes the locks and leases of the lineage that are no longer live, as
// handoffHeld says, and writes nothing else, and a refusal writes nothing. A session that does not exist passes.
func (c coordination) CheckHandoffSettled(ctx context.Context, session string) error {
	s := c.s
	return s.write(ctx, func(tx *sql.Tx) error { return s.requireSettled(ctx, tx, session) })
}

// ClaimHandoff moves the waiting handoff of the session to running with this process as its claimer, and answers whether it did. Of
// several claims at once exactly one moves the row. A process without a key in the process list gets sessions.ErrNoProcess, because a
// claim names a claimer that the reclaim can judge.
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

// ClaimHandoffs claims for this process every session of the profile that waits for a handoff to the chat app named platform, oldest
// start first, in one write, and returns their ids. A session that another live process owns waits until that process releases it,
// because the process that requested the handoff releases the session once its note is delivered. A process without a key in the
// process list gets sessions.ErrNoProcess.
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

// CompleteHandoff marks the handoff of the session completed and clears its error, whatever state it is in. A session that does not
// exist writes nothing.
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

// FailHandoff marks the handoff of the session failed with failure cut by authority.HandoffError, and answers whether a row changed.
// With only, it changes only a handoff in one of those states, and an empty only is no condition. A state in only outside
// authority.HandoffStatuses is an invalid_params refusal for field only, with nothing written.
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

// ReturnHandoff puts the claimed handoff of the session back to wait and clears its claimer, because the process that moved the session
// still releases it, and the handoff is claimed again once it did. A handoff in any other state stays as it is.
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

// claimedHandoff is a running handoff and the process key of its claimer, empty when none was recorded
type claimedHandoff struct {
	session, claimer string
}

// ReclaimHandoffs settles the running handoffs of the profile to the chat app named platform whose claimer process is gone. A claimer
// that was never recorded counts as gone, and this process is never gone. The claimers are judged before the write, because the test
// whether a process runs reads its lock file, and the write settles only a handoff that still runs under the same claimer. A handoff
// whose session has no route and no chat peer yet waits again with no claimer, because nothing was sent to the chat and the move can
// still complete. One whose session has a route or a chat peer fails with failure cut by authority.HandoffError, because the claimer may
// have sent the turn before it stopped. A store failure is logged and answers nothing reclaimed.
func (c coordination) ReclaimHandoffs(ctx context.Context, profile, platform, failure string) authority.HandoffReclaim {
	s := c.s
	running, err := s.runningHandoffs(ctx, profile, platform)
	if err != nil {
		log.Warn().Err(err).Str("profile", profile).Str("platform", platform).
			Msg("Handoffs that a stopped icebath was carrying out could not be read, so they stay as they are")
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
			Msg("Handoffs that a stopped icebath was carrying out could not be settled, so they stay as they are")
		return authority.HandoffReclaim{}
	}
	if settledIDs := slices.Concat(out.Requeued, out.Failed); len(settledIDs) > 0 {
		s.changed(settledIDs...)
	}
	return out
}

// runningHandoffs returns the running handoffs of the profile to the chat app named platform with their claimers, oldest start first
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

// Handoff returns the handoff state of the session, and nil for a session that does not exist, has no handoff state or stores a state
// outside authority.HandoffStatuses. A store failure is logged and answers nil.
func (c coordination) Handoff(ctx context.Context, session string) *authority.HandoffState {
	db, done, err := c.s.read(ctx)
	if err != nil {
		log.Warn().Err(err).Str("session", session).Msg("The handoff state of a session could not be read")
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
		log.Warn().Err(err).Str("session", session).Msg("The handoff state of a session could not be read")
		return nil
	case !state.Valid:
		return nil
	}
	status := authority.HandoffStatus(state.String)
	if !status.Valid() {
		log.Warn().Str("session", session).Str("state", state.String).
			Msg("A session stores a handoff state icebath does not know, so it reads as none")
		return nil
	}
	return &authority.HandoffState{State: status, Platform: platform.String, Error: failure.String}
}

// PendingHandoffs returns the sessions that wait for a handoff, oldest start first: the sessions of the profile, or of every profile when
// profile is empty. A store failure is logged and answers none.
func (c coordination) PendingHandoffs(ctx context.Context, profile string) []authority.PendingHandoff {
	db, done, err := c.s.read(ctx)
	if err != nil {
		log.Warn().Err(err).Str("profile", profile).Msg("The sessions waiting for a handoff could not be read")
		return nil
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT id, COALESCE(handoff_platform, ''), COALESCE(title, ''), started_at FROM sessions
		WHERE handoff_state = 'pending' AND (? = '' OR profile = ?) ORDER BY started_at, id`, profile, profile)
	if err != nil {
		log.Warn().Err(err).Str("profile", profile).Msg("The sessions waiting for a handoff could not be read")
		return nil
	}
	defer rows.Close()
	var out []authority.PendingHandoff
	for rows.Next() {
		var pending authority.PendingHandoff
		var started float64
		if err := rows.Scan(&pending.Session, &pending.Platform, &pending.Title, &started); err != nil {
			log.Warn().Err(err).Str("profile", profile).Msg("The sessions waiting for a handoff could not be read")
			return nil
		}
		pending.Started = fromSeconds(started)
		out = append(out, pending)
	}
	if err := rows.Err(); err != nil {
		log.Warn().Err(err).Str("profile", profile).Msg("The sessions waiting for a handoff could not be read")
		return nil
	}
	return out
}

// HasPendingHandoffs reports whether a session of the profile waits for a handoff, a session of any profile when profile is empty.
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

// requireSettled refuses with *fault.HandoffUnsettled while durable work owns the runtime lineage of the session, inside the caller's
// write. The lineage is runtimeLineage's: the session, its physical target, its local owner and their compression relatives. Its members
// are checked in sorted order, each with its admissions and worker executions before its locks. An admission or execution whose outcome
// is unknown is unknown_execution. A queued or started admission, a registered or running execution, and a live compression lock or turn
// lease on a member that a summary has not ended are session_busy. Settled admissions and ended executions own nothing. A lock or lease
// that is no longer live is deleted on the way, as handoffHeld says, and the caller's write rolls that back with a refusal. A local
// receipt whose lineage does not validate refuses as runtimeLineage refuses it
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

// handoffHeld reports whether a live compression lock, and then whether a live turn lease, holds the session: one that has not expired
// and whose holder's process holderLives reports running, so a holder that names no process waits for its expiry. A lock or lease that
// is no longer live is deleted in the caller's write by its key and its holder, as the guard of a rewrite deletes it (liveHold), so a
// holder whose lease lapsed can no longer revive it with a refresh once the handoff went ahead. A session that a summary ended holds
// neither and keeps both as they are, because its continuation carries them. The turn lease is the one on the conversation of the
// session, or on the session id when it has no conversation or does not exist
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
