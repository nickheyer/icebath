package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
)

// The verbs below keep the viewer closes, a session close that a client window asked for and that the process running the session
// carries out, read the input ledger for pending work, and end sessions only when the ledger allows it. A viewer close is a state_meta
// record under closePrefix and the session id, and its record is the text the caller stored

// localPrefix begins the id of every bound local session, the id authority.LocalID derives. The ledger names a local session by that id,
// which a segment of the conversation carries as its chat id
const localPrefix = "local-"

// StoreViewerClose stores the record as the pending viewer close of the session, over any record stored before, under the epoch fence.
func (s *store) StoreViewerClose(ctx context.Context, epoch authority.Epoch, session, record string) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := s.fence(ctx, tx, epoch); err != nil {
			return err
		}
		return setMeta(ctx, tx, closePrefix+session, record)
	})
	return typed(err, session)
}

// ForgetViewerClose deletes the stored close of the session while it is exactly the record, under the epoch fence, and reports whether it
// deleted one: the close completed or was cancelled.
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

// ForgetFinishedViewerCloses deletes in one write under the epoch fence every stored close that has nothing left to finish, and returns
// how many it deleted. A close has nothing left when the session it names holds a local receipt whose target ended other than by a
// summary, the session has no queued, started or unknown input, and neither the session nor the target has a live worker. A close whose
// session holds no receipt stays.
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

// ViewerClose returns the stored close record of the session and true, and false when it has none.
func (s *store) ViewerClose(ctx context.Context, session string) (string, bool, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return "", false, err
	}
	defer done()
	return meta(ctx, db, closePrefix+session)
}

// ViewerCloses returns every stored close, ordered by session and then by record.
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

// pendingProbe reads the status of an input on the session ?1 that is not terminal, or else of a worker execution on it that is not
// terminal. Each list names every status but terminal that the table's check allows, so the probe seeks the live rows in the session and
// status index and never reads the settled history of the session
const pendingProbe = `SELECT status FROM admissions WHERE session_id = ?1 AND status IN ('queued', 'started', 'unknown')
	UNION ALL SELECT status FROM worker_executions WHERE session_id = ?1 AND status IN ('registered', 'running', 'unknown') LIMIT 1`

// pendingStatus returns the status of an input on the session that is not terminal, or else the status of a worker execution on it that
// is not terminal, and an empty text when there is neither
func pendingStatus(ctx context.Context, q querier, session string) (string, error) {
	var status string
	err := q.QueryRowContext(ctx, pendingProbe, session).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return status, err
}

// PendingLedgerStatus returns, in one read, the status of an input for key that is not terminal, or else the status of a worker execution
// on key that is not terminal, and an empty text when there is neither. Among several of one kind, any one may answer.
func (s *store) PendingLedgerStatus(ctx context.Context, key string) (string, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return "", err
	}
	defer done()
	return pendingStatus(ctx, db, key)
}

// EndUnlessLedgerBusy ends the session with the reason unless the input ledger or a live worker holds work for the session, for key, for
// the local id that the session carries as its chat id, or for the creation id of the local conversation the session belongs to, where an
// empty key names no key. The check and the end are one write with no epoch fence, because a viewer that never began an epoch runs it. It
// reports true when it ended the session, when the session had ended before, which keeps its first end, and when no such session exists.
// An end for a reset reason moves the conversation generation of the session's chat forward.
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

// EndAfterSettlement ends the session with the reason in one conditional write, when the epoch is live and held by this process, the
// runtime generation of the session is the generation of settled, the admission is terminal on the session with the epoch and the
// generation of settled, no input and no worker execution on the session is pending, and the session is open. Every miss, a retired
// epoch included, is false and no refusal. An end for a reset reason moves the conversation generation of the session's chat forward.
func (s *store) EndAfterSettlement(ctx context.Context, epoch authority.Epoch, session, admission string, settled authority.Fence,
	reason string) (bool, error) {
	var ended bool
	err := s.write(ctx, func(tx *sql.Tx) error {
		var err error
		ended, err = endAndBump(ctx, tx, `UPDATE sessions SET ended_at = ?, end_reason = ? WHERE id = ?3 AND ended_at IS NULL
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

// endAndBump runs the end of the session that the statement writes, and reports whether it ended the session. Only an end the statement
// wrote moves the conversation generation, so an end that changed nothing never turns the chat over to a new conversation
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

// resetReason reports whether an end for the reason starts the chat of the session over: a reset, a switch, an idle or daily start, a
// suspension or an expired resume. A summary continues the same conversation, and a new session in a window has no chat to turn over
func resetReason(reason string) bool {
	return sessions.Boundary(reason) && reason != sessions.EndNewSession
}

// bumpConversation moves the conversation generation of the chat the session belongs to forward by one, inside the write that ended the
// session for the reason, when the reason starts the chat over. The chat is the surface label and the session key of the session, and a
// session without either has no chat. The generation only goes up and its row is never deleted, so the prompt cache scope of a
// conversation that ended is never handed out again, also after the session is deleted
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
