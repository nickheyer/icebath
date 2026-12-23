package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
)

// Viewer close tracking in state_meta (under closePrefix + session ID), pending ledger probes, and ledger-gated session ending.

// localPrefix identifies bound local session IDs derived by authority.LocalID and referenced in chat_id/ledger records.
const localPrefix = "local-"

// StoreViewerClose upserts the pending viewer close record for session under the epoch fence.
func (s *store) StoreViewerClose(ctx context.Context, epoch authority.Epoch, session, record string) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := s.fence(ctx, tx, epoch); err != nil {
			return err
		}
		return setMeta(ctx, tx, closePrefix+session, record)
	})
	return typed(err, session)
}

// ForgetViewerClose removes session's viewer close record under the epoch fence if it still matches record, reporting whether one was deleted.
func (s *store) ForgetViewerClose(ctx context.Context, epoch authority.Epoch, session, record string) (bool, error) {
	var forgot bool
	err := s.write(ctx, func(tx *sql.Tx) error {
		forgot = false
		if err := s.fence(ctx, tx, epoch); err != nil {
			return err
		}
		deleted, err := tx.ExecContext(ctx, `DELETE FROM state_meta WHERE key = ? AND value = ?`, closePrefix+session, record)
		if err != nil {
			return err
		}
		n, err := deleted.RowsAffected()
		forgot = n > 0
		return err
	})
	if err != nil {
		return false, typed(err, session)
	}
	return forgot, nil
}

// ForgetFinishedViewerCloses removes all viewer closes under the epoch fence if their target non-compaction session ended without pending ledger work.
func (s *store) ForgetFinishedViewerCloses(ctx context.Context, epoch authority.Epoch) (int, error) {
	var forgot int64
	err := s.write(ctx, func(tx *sql.Tx) error {
		forgot = 0
		if err := s.fence(ctx, tx, epoch); err != nil {
			return err
		}
		start := len(closePrefix) + 1
		deleted, err := tx.ExecContext(ctx, `DELETE FROM state_meta WHERE key IN (SELECT c.key FROM state_meta c
			JOIN session_receipts r ON r.session_id = substr(c.key, ?1)
			JOIN sessions s ON s.id = r.target_id
			WHERE c.key GLOB ?2 AND s.ended_at IS NOT NULL AND COALESCE(s.end_reason, '') <> ?3
			AND NOT EXISTS (SELECT 1 FROM admissions a WHERE a.session_id = substr(c.key, ?1) AND a.status IN ('queued', 'started', 'unknown'))
			AND NOT EXISTS (SELECT 1 FROM worker_executions w WHERE w.session_id IN (substr(c.key, ?1), s.id)
				AND w.status IN ('registered', 'running', 'unknown')))`, start, closePrefix+"*", sessions.EndCompression)
		if err != nil {
			return err
		}
		forgot, err = deleted.RowsAffected()
		return err
	})
	if err != nil {
		return 0, typed(err, "")
	}
	return int(forgot), nil
}

// ViewerClose returns the stored close record for session and whether one exists.
func (s *store) ViewerClose(ctx context.Context, session string) (string, bool, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return "", false, err
	}
	defer done()
	return meta(ctx, db, closePrefix+session)
}

// ViewerCloses lists all stored viewer closes ordered by session and record.
func (s *store) ViewerCloses(ctx context.Context) ([]authority.StoredClose, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT substr(key, ?), COALESCE(value, '') FROM state_meta WHERE key GLOB ?`, len(closePrefix)+1,
		closePrefix+"*")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var closes []authority.StoredClose
	for rows.Next() {
		var stored authority.StoredClose
		if err := rows.Scan(&stored.Session, &stored.Record); err != nil {
			return nil, err
		}
		closes = append(closes, stored)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortFunc(closes, func(a, b authority.StoredClose) int {
		return cmp.Or(strings.Compare(a.Session, b.Session), strings.Compare(a.Record, b.Record))
	})
	return closes, nil
}

// pendingProbe queries the non-terminal status of any admission or worker execution for session ?1 using the (session_id, status) index.
const pendingProbe = `SELECT status FROM admissions WHERE session_id = ?1 AND status IN ('queued', 'started', 'unknown')
	UNION ALL SELECT status FROM worker_executions WHERE session_id = ?1 AND status IN ('registered', 'running', 'unknown') LIMIT 1`

// pendingStatus returns any non-terminal admission or worker execution status for session, or empty if idle.
func pendingStatus(ctx context.Context, q querier, session string) (string, error) {
	var status string
	err := q.QueryRowContext(ctx, pendingProbe, session).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return status, err
}

// PendingLedgerStatus returns a non-terminal admission or execution status for key if any exists.
func (s *store) PendingLedgerStatus(ctx context.Context, key string) (string, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return "", err
	}
	defer done()
	return pendingStatus(ctx, db, key)
}

// EndUnlessLedgerBusy ends session unless pending admissions or executions exist on session, key, bound chat_id, or local conversation root.
// Already-ended and missing sessions return true, and reset reasons advance conversation generation.
func (s *store) EndUnlessLedgerBusy(ctx context.Context, session, key, reason string) (bool, error) {
	var free, ended bool
	err := s.write(ctx, func(tx *sql.Tx) error {
		free, ended = false, false
		var chat string
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(chat_id, '') FROM sessions WHERE id = ?`, session).Scan(&chat)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		owner, err := receiptOwner(ctx, tx, session)
		if err != nil {
			return err
		}
		ids := []string{session, key, owner}
		if strings.HasPrefix(chat, localPrefix) {
			ids = append(ids, chat)
		}
		for _, id := range ids {
			if id == "" {
				continue
			}
			status, err := pendingStatus(ctx, tx, id)
			if err != nil || status != "" {
				return err
			}
		}
		free = true
		ended, err = endSession(ctx, tx, session, reason)
		return err
	})
	if err != nil {
		return false, err
	}
	if ended {
		s.changed(session)
	}
	return free, nil
}

// EndAfterSettlement atomically ends an open idle session matching the active epoch, turn generation, and settled admission, advancing
// conversation generation on reset reasons and returning false without error on any mismatch.
func (s *store) EndAfterSettlement(ctx context.Context, epoch authority.Epoch, session, admission string, settled authority.Fence,
	reason string) (bool, error) {
	var ended bool
	err := s.write(ctx, func(tx *sql.Tx) error {
		var err error
		ended, err = endAndBump(ctx, tx, `UPDATE sessions SET ended_at = ?, end_reason = ?, abandoned_by = '' WHERE id = ?3 AND ended_at IS NULL
			AND runtime_generation = ?4
			AND EXISTS (SELECT 1 FROM runtime_epochs WHERE epoch = ? AND holder = ? AND retired_at IS NULL)
			AND EXISTS (SELECT 1 FROM admissions WHERE admission_id = ? AND session_id = ?3 AND status = 'terminal' AND generation = ?4
				AND owner_epoch = ?)
			AND NOT EXISTS (SELECT 1 FROM admissions WHERE session_id = ?3 AND status IN ('queued', 'started', 'unknown'))
			AND NOT EXISTS (SELECT 1 FROM worker_executions WHERE session_id = ?3 AND status IN ('registered', 'running', 'unknown'))`,
			[]any{now(), reason, session, int64(settled.Generation), int64(epoch), s.self(), admission, int64(settled.Epoch)}, session, reason)
		return err
	})
	if err != nil {
		return false, err
	}
	if ended {
		s.changed(session)
	}
	return ended, nil
}

// endAndBump executes statement and bumps conversation generation only when a session row was newly ended.
func endAndBump(ctx context.Context, tx *sql.Tx, query string, args []any, session, reason string) (bool, error) {
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	return true, bumpConversation(ctx, tx, session, reason)
}

// resetReason reports whether ending for reason starts a fresh conversation (compaction and new window sessions do not).
func resetReason(reason string) bool {
	return sessions.Boundary(reason) && reason != sessions.EndNewSession
}

// bumpConversation increments conversation generation monotonically on reset ends so prompt-cache scopes are never reused even after deletion.
func bumpConversation(ctx context.Context, tx *sql.Tx, session, reason string) error {
	if !resetReason(reason) {
		return nil
	}
	var label, key string
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(surface, ''), source), COALESCE(session_key, '') FROM sessions WHERE id = ?`,
		session).Scan(&label, &key)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	label, key = strings.TrimSpace(label), strings.TrimSpace(key)
	if label == "" || key == "" {
		return nil
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO conversation_generations (source, session_key, generation) VALUES (?, ?, 1)
		ON CONFLICT(source, session_key) DO UPDATE SET generation = conversation_generations.generation + 1`, label, key)
	return err
}
