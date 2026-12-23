package sessions

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// RetainRefused retains the starting user message of a provider-refused turn with a refusal notice
// while rewinding later model-visible rows.
func (s *store) RetainRefused(ctx context.Context, id string, boundary int64, notice string) (bool, error) {
	if strings.TrimSpace(notice) == "" {
		return false, fault.Refuse(fault.ReasonInvalidParams, "notice", "a refused turn requires a refusal notice")
	}
	var start int64
	var active []int64
	// Active rows represent the model-visible history, so one read supplies both the turn start and the active IDs to rewind.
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

// refusedStart returns the starting row ID of the refused turn and the session's active row IDs in ID order:
// the boundary if it is an active user row of the session, or the latest user turn otherwise. It returns 0 if the session has no user turn.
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

// retainIn executes the RetainRefused write inside tx: run turn-write guards and session-lease checks,
// rewind from start onward while preserving any summary handoff, re-show user-sent starts as refused,
// and update notices and turn counts. Internal starts written by icebath (hidden prompts or notes) are removed with the turn.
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
	// Resolve the displayed row for a user-sent start before rewinding hides it: either the start itself,
	// or the folded row that displays it while the model sees an internal copy. Never-displayed messages stay hidden.
	shown := int64(0)
	if turn != nil {
		err := tx.QueryRowContext(ctx, `SELECT id FROM messages WHERE session_id = ?1 AND message_uid = ?2 AND model_only = 0
			AND ((active = 1 AND id >= ?3) OR (active = 0 AND compacted = 1)) ORDER BY active DESC, id DESC LIMIT 1`, id, head.GetUid(), start).
			Scan(&shown)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	// Rewind the start row and all later rows: active rows by ID and folded rows by position.
	if _, err := takeBack(ctx, tx, id, start, start); err != nil {
		return err
	}
	if handoff != nil {
		if err := insert(ctx, tx, id, handoff); err != nil {
			return err
		}
	}
	// Preserve post-turn notices after the refused message, or after the last kept message if none is re-shown.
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
