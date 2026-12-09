package sessions

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The verb of sessions.Refusals: a turn that a provider's safety filter refused leaves what the model reads, and the message that started it
// stays on screen with the notice of the refusal

func (s *store) RetainRefused(ctx context.Context, id string, boundary int64, notice string) (bool, error) {
	if strings.TrimSpace(notice) == "" {
		return false, fault.Refuse(fault.ReasonInvalidParams, "notice", "a refused turn needs the notice its message is shown with")
	}
	var start int64
	var active []int64
	// The active rows are the rows the model reads, so one read gives the start of the turn and the active ids the write holds
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		durable, err := messages(ctx, db, id, sessions.Model)
		if err != nil {
			return err
		}
		start, active, err = refusedStart(id, boundary, durable)
		return err
	})
	if err != nil || start == 0 {
		return false, err
	}
	err = s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		return s.retainIn(ctx, tx, id, start, active, notice)
	})
	if err != nil {
		return false, err
	}
	s.changed(id)
	return true, nil
}

// refusedStart returns the row that starts the refused turn and the ids of the active rows of the session, read in id order: the boundary
// when it is an active user row of the session, else the newest user turn as a rewind counts the turns. It returns 0 when the session has
// no user turn
func refusedStart(id string, boundary int64, durable []*sessionsv1.Message) (int64, []int64, error) {
	active := make([]int64, len(durable))
	start := int64(0)
	for i, m := range durable {
		active[i] = m.GetId()
		if boundary > 0 && m.GetId() == boundary && m.GetRole() == sessionsv1.Role_ROLE_USER {
			start = boundary
		}
	}
	if start > 0 {
		return start, active, nil
	}
	plan, err := planRewind(id, -1, sessions.RewindAsk{}, durable)
	switch {
	case errors.Is(err, sessions.ErrRewindTarget):
		return 0, nil, nil
	case err != nil:
		return 0, nil, err
	}
	return plan.Target, active, nil
}

// retainIn is the write of RetainRefused, in the transaction: the guards of a write a turn makes and the leases on the session, the active
// ids the read found, and then the rewind of the start and every later row with the handoff of a summary carrier kept, the start shown again
// as refused when the user sent it, the notices, the rewind count and the counts. A start icebath wrote, such as a hidden prompt or a note,
// leaves with its turn and is not shown
func (s *store) retainIn(ctx context.Context, tx *sql.Tx, id string, start int64, active []int64, notice string) error {
	if err := s.turnGuards(ctx, tx, id, true); err != nil {
		return err
	}
	if err := sameActive(ctx, tx, id, active); err != nil {
		return err
	}
	head, err := scanMessage(tx.QueryRowContext(ctx, `SELECT `+messageColumns+` FROM messages WHERE id = ? AND session_id = ? AND active = 1`,
		start, id))
	if errors.Is(err, sql.ErrNoRows) {
		return sessions.ErrRewindTarget
	}
	if err != nil {
		return err
	}
	if head.GetRole() != sessionsv1.Role_ROLE_USER {
		return sessions.ErrRewindTarget
	}
	handoff, turn := turnOf(head)
	// The row the user was shown of a start the user sent, read before the rewind takes it out of sight: the start itself, or the folded row
	// of the same message that shows it while the model reads a copy only the model sees. A message the user was never shown here stays
	// hidden
	shown := int64(0)
	if turn != nil {
		err := tx.QueryRowContext(ctx, `SELECT id FROM messages WHERE session_id = ?1 AND message_uid = ?2 AND model_only = 0
			AND ((active = 1 AND id >= ?3) OR (active = 0 AND compacted = 1)) ORDER BY active DESC, id DESC LIMIT 1`, id, head.GetUid(), start).
			Scan(&shown)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	// The start and every later row go the way a rewind takes them back: the active rows by id, and the folded rows by place
	if _, err := takeBack(ctx, tx, id, start, start); err != nil {
		return err
	}
	if handoff != nil {
		if err := insert(ctx, tx, id, handoff); err != nil {
			return err
		}
	}
	// The notices shown after the turn stay after the refused message, or after the last message kept when none is shown again
	from := start
	if shown > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET compacted = 1, display_kind = ?, display_metadata = json_set(CASE
			WHEN json_valid(display_metadata) THEN CASE json_type(display_metadata) WHEN 'object' THEN display_metadata ELSE '{}' END ELSE '{}' END,
			'$.content_refused', json_object('notice', ?)) WHERE id = ?`, sessions.RefusedKind, notice, shown); err != nil {
			return err
		}
		from = start + 1
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET rewind_count = rewind_count + 1 WHERE id = ?`, id); err != nil {
		return err
	}
	if err := keepNotes(ctx, tx, id, from); err != nil {
		return err
	}
	return recount(ctx, tx, id)
}
