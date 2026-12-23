package sessions

import (
	"context"
	"database/sql"
	"errors"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Idempotent insertion of detached results (delegation deliveries or job completion notices) keyed by once_key.

func (s *store) AppendOnce(ctx context.Context, id, key string, message *sessionsv1.Message) (int64, bool, error) {
	// Normalize key to UTF-8 matching how insert stores once_key.
	key = storedText(key)
	if key == "" {
		return 0, false, fault.Refuse(fault.ReasonInvalidParams, "key", "Detached results require a non-empty key.")
	}
	if message == nil {
		return 0, false, fault.Refuse(fault.ReasonInvalidParams, "message", "Detached results require a message.")
	}
	// Restore message fields on retry or rollback so callers never observe partial mutations.
	given, role, once := asGiven([]*sessionsv1.Message{message}), message.GetRole(), message.GetOnce()
	reset := func() {
		given()
		message.Role, message.Once = role, once
	}
	var row int64
	stored := false
	err := s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		reset()
		row, stored = 0, false
		found, err := onceRow(ctx, tx, id, key)
		if err != nil || found != 0 {
			row = found
			return err
		}
		if err := s.detachedGuards(ctx, tx, id); err != nil {
			return err
		}
		message.Role, message.Once = sessionsv1.Role_ROLE_USER, key
		if err := insert(ctx, tx, id, message); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET message_count = message_count + 1 WHERE id = ?`, id); err != nil {
			return err
		}
		row, stored = message.GetId(), true
		return nil
	})
	if err != nil {
		reset()
		return 0, false, err
	}
	if stored {
		s.changed(id)
	}
	return row, stored, nil
}

// onceRow returns the row ID matching key across session id and its compression ancestors,
// preferring an active row in id first, then the earliest matching row (including compacted or rewound rows).
func onceRow(ctx context.Context, q querier, id, key string) (int64, error) {
	var row int64
	err := q.QueryRowContext(ctx, `WITH RECURSIVE lineage(id) AS (SELECT ?1
		UNION SELECT s.parent_session_id FROM sessions s JOIN lineage l ON s.id = l.id JOIN sessions p ON p.id = s.parent_session_id
		WHERE p.end_reason = ?2 AND s.relation = ?3)
		SELECT m.id FROM messages m WHERE m.once_key = ?4 AND m.session_id IN (SELECT id FROM lineage)
		ORDER BY m.session_id = ?1 AND m.active = 1 DESC, m.id LIMIT 1`,
		id, sessions.EndCompression, sessions.RelationContinuation, key).Scan(&row)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return row, err
}

// detachedGuards rejects appending a detached result while another process owns the session,
// a live turn lease or running admission is active, or the session was closed by compression.
func (s *store) detachedGuards(ctx context.Context, tx *sql.Tx, id string) error {
	if err := s.check(ctx, tx, id, false); err != nil {
		return err
	}
	// Check ended_at alongside end_reason to distinguish closed sessions from untimed markers.
	var conversation, reason string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(conversation_id, ''), id), CASE WHEN ended_at IS NOT NULL THEN COALESCE(end_reason, '')
		ELSE '' END FROM sessions WHERE id = ?`, id).Scan(&conversation, &reason); err != nil {
		return err
	}
	running := "A reply is running in session " + id + "; result delivery must wait until it finishes."
	live, err := s.liveHold(ctx, tx, "session_turn_leases", "conversation_id", conversation)
	if err != nil {
		return err
	}
	if live {
		return fault.TurnLeaseLost(id, running)
	}
	if live, err = s.turnRuns(ctx, tx, id); err != nil {
		return err
	}
	if live {
		return fault.TurnLeaseLost(id, running)
	}
	if reason == sessions.EndCompression {
		tip, err := tipOn(ctx, tx, id)
		if err != nil {
			return err
		}
		return &fault.CompressionClosed{Session: id, Tip: tip}
	}
	return nil
}

// turnRuns reports whether any live process has an unretired started admission for session id.
func (s *store) turnRuns(ctx context.Context, q querier, id string) (bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT e.holder FROM admissions a JOIN runtime_epochs e ON e.epoch = a.owner_epoch
		WHERE a.session_id = ? AND a.status = 'started' AND e.retired_at IS NULL`, id)
	if err != nil {
		return false, err
	}
	holders, err := collect(rows)
	if err != nil {
		return false, err
	}
	for _, holder := range holders {
		if s.alive(holder) {
			return true, nil
		}
	}
	return false, nil
}
