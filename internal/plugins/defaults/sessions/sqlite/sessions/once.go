package sessions

import (
	"context"
	"database/sql"
	"errors"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// A result that arrives between turns, the delivery of a background delegation or the note about a finished job nobody watched, lands in
// the conversation once (upstream detached_results.py). Its key, sessions.DeliveryKey or sessions.CompletionKey, is stored with the row, and
// the look for an earlier row with the key and the insert share one write, so two processes that store the same result store it once

func (s *store) AppendOnce(ctx context.Context, id, key string, message *sessionsv1.Message) (int64, bool, error) {
	// The row keeps the key as UTF-8, as insert stores every text, so the look for an earlier row uses the key as it is kept
	key = storedText(key)
	if key == "" {
		return 0, false, fault.Refuse(fault.ReasonInvalidParams, "key", "A detached result needs a key so it is stored once.")
	}
	if message == nil {
		return 0, false, fault.Refuse(fault.ReasonInvalidParams, "message", "A detached result needs a message to store.")
	}
	// A write tried again, and a write that failed, leave the message as it was given: no id, time, uid or version of a rolled back insert,
	// and the role and key it came with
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

// onceRow returns the id of a row that holds the once key in the session or in an earlier segment of its compression lineage, and 0 when
// none holds it. The lineage runs from the session up through each session it continues as a summary's continuation, while the session it
// continues ended by that summary. Rows of every state count, a rewound or folded row too, since the result reached the conversation once
// already. The active row of the session comes first, the copy a compaction or a continuation carried in place of the first row, so a
// caller reads the row the model has; else the first row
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

// detachedGuards refuses a new detached row of the session inside the caller's write. Another live process that runs the session refuses
// with *sessions.Elsewhere, which has the kind fault.ErrTurnLeaseLost, and a dead owner is released. A live turn lease on the conversation
// of the session refuses with fault.TurnLeaseLost, and a lease that expired or whose process ended is deleted, which also fences a late
// write of its holder. A turn that a live process started on an input of the session refuses the same way. Last, a session a summary ended
// refuses with a *fault.CompressionClosed naming the tip of its chain, so the caller stores the result there
func (s *store) detachedGuards(ctx context.Context, tx *sql.Tx, id string) error {
	if err := s.check(ctx, tx, id, false); err != nil {
		return err
	}
	// A summary ended the session only when it has an end time with that reason, as upstream's _ended_by_compression reads it
	var conversation, reason string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(conversation_id, ''), id), CASE WHEN ended_at IS NOT NULL THEN COALESCE(end_reason, '')
		ELSE '' END FROM sessions WHERE id = ?`, id).Scan(&conversation, &reason); err != nil {
		return err
	}
	running := "A reply is running in session " + id + ", so the result waits until it ends."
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

// turnRuns reports whether a turn runs on an input of the session: an input that started under an epoch that is not retired, of a process
// that still runs. An input whose process ended is taken over by the next takeover and does not count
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
