package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

func (s *store) Retract(ctx context.Context, id, platform, text string, reworded map[string]string) ([]*sessionsv1.Message, error) {
	var changed []int64
	// touched tracks all modified session IDs so the change feed notifies watchers.
	var touched []string
	// found queries matching message row IDs and non-empty message UIDs.
	found := func(tx *sql.Tx, query string, args ...any) ([]int64, []any, error) {
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, nil, err
		}
		defer rows.Close()
		var ids []int64
		var uids []any
		for rows.Next() {
			var row int64
			var uid string
			if err := rows.Scan(&row, &uid); err != nil {
				return nil, nil, err
			}
			ids = append(ids, row)
			if uid != "" {
				uids = append(uids, uid)
			}
		}
		return ids, uids, rows.Err()
	}
	// apply updates matched rows by ID and their copies across sessions by UID.
	apply := func(tx *sql.Tx, set string, values []any, ids []int64, uids []any) error {
		for _, row := range ids {
			if _, err := tx.ExecContext(ctx, `UPDATE messages SET `+set+` WHERE id = ?`, append(slices.Clone(values), row)...); err != nil {
				return err
			}
		}
		if len(uids) == 0 {
			return nil
		}
		marks := strings.TrimSuffix(strings.Repeat("?, ", len(uids)), ", ")
		held, err := tx.QueryContext(ctx, `SELECT DISTINCT session_id FROM messages WHERE role = 'user' AND message_uid IN (`+marks+`)`, uids...)
		if err != nil {
			return err
		}
		defer held.Close()
		var copies []string
		for held.Next() {
			var session string
			if err := held.Scan(&session); err != nil {
				return err
			}
			if !slices.Contains(copies, session) {
				copies = append(copies, session)
			}
		}
		if err := held.Err(); err != nil {
			return err
		}
		// Skip copies in sessions owned by another live process.
		var allowed []any
		for _, session := range copies {
			if session != id {
				if err := s.check(ctx, tx, session, false); err != nil {
					if _, elsewhere := errors.AsType[*sessions.Elsewhere](err); elsewhere {
						continue
					}
					return err
				}
			}
			allowed = append(allowed, session)
			if !slices.Contains(touched, session) {
				touched = append(touched, session)
			}
		}
		if len(allowed) == 0 {
			return nil
		}
		// Exclude rows already updated by ID so replacements do not double-apply.
		args := append(slices.Clone(values), uids...)
		args = append(args, allowed...)
		done := ` AND session_id IN (` + strings.TrimSuffix(strings.Repeat("?, ", len(allowed)), ", ") + `)`
		if len(ids) > 0 {
			done += ` AND id NOT IN (` + strings.TrimSuffix(strings.Repeat("?, ", len(ids)), ", ") + `)`
			for _, row := range ids {
				args = append(args, row)
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE messages SET `+set+` WHERE role = 'user' AND message_uid IN (`+marks+`)`+done, args...)
		return err
	}
	err := s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		changed, touched = changed[:0], []string{id}
		if platform != "" {
			// A single row delivering multiple steers stores one steer ID per line.
			ids, uids, err := found(tx, `SELECT id, message_uid FROM messages WHERE session_id = ? AND role = 'user' AND platform_message_id IS NOT NULL
				AND instr(char(10) || platform_message_id || char(10), char(10) || ? || char(10)) > 0`, id, platform)
			if err != nil {
				return err
			}
			// Clear withheld prompt and typed ask metadata along with the retracted content.
			if err := apply(tx, `content = ?, api_content = NULL, payload = NULL, display_metadata = CASE WHEN json_valid(display_metadata)
				THEN NULLIF(json_remove(display_metadata, '$.withheld_prompt', '$.typed_ask'), '{}') ELSE display_metadata END`,
				[]any{strings.ToValidUTF8(text, "�")}, ids, uids); err != nil {
				return err
			}
			changed = append(changed, ids...)
		}
		for _, old := range slices.Sorted(maps.Keys(reworded)) {
			if old == "" {
				continue
			}
			ids, uids, err := found(tx, `SELECT id, message_uid FROM messages WHERE session_id = ? AND role = 'user'
				AND (instr(COALESCE(content, ''), ?) > 0 OR instr(COALESCE(api_content, ''), ?) > 0 OR instr(`+withheldText+`, ?) > 0)`, id, old,
				old, old)
			if err != nil {
				return err
			}
			// Clear typed_ask metadata when content changes because it references the original text.
			if err := apply(tx, `display_metadata = CASE WHEN instr(COALESCE(content, ''), ?) > 0 THEN CASE WHEN json_valid(display_metadata)
				THEN NULLIF(json_remove(display_metadata, '$.typed_ask'), '{}') ELSE display_metadata END ELSE display_metadata END`, []any{old}, ids,
				uids); err != nil {
				return err
			}
			to := strings.ToValidUTF8(reworded[old], "�")
			if err := apply(tx, `content = replace(content, ?, ?), api_content = replace(api_content, ?, ?), display_metadata = CASE WHEN
				json_valid(display_metadata) THEN CASE json_type(display_metadata, '$.withheld_prompt') WHEN 'text' THEN json_set(display_metadata,
				'$.withheld_prompt', replace(json_extract(display_metadata, '$.withheld_prompt'), ?, ?)) ELSE display_metadata END
				ELSE display_metadata END`, []any{old, to, old, to, old, to}, ids, uids); err != nil {
				return err
			}
			changed = append(changed, ids...)
		}
		return nil
	})
	if err != nil || len(changed) == 0 {
		return nil, err
	}
	s.changed(touched...)
	all, err := s.Messages(ctx, id, sessions.Display)
	if err != nil {
		return nil, err
	}
	var out []*sessionsv1.Message
	for _, m := range all {
		if slices.Contains(changed, m.GetId()) {
			out = append(out, m)
		}
	}
	return out, nil
}

func (s *store) Rewind(ctx context.Context, id string, message int64) (int, error) {
	count := 0
	err := s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		// Enforce turn write guards (compressed-session, compression-lock, and turn-lease checks), reclaiming stale locks and leases.
		if err := s.turnGuards(ctx, tx, id, true); err != nil {
			return err
		}
		var roleText, uid string
		var active, compacted int
		err := tx.QueryRowContext(ctx, `SELECT role, active, compacted, message_uid FROM messages WHERE id = ? AND session_id = ?`, message, id).
			Scan(&roleText, &active, &compacted, &uid)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("session %s has no message %d to rewind to", id, message)
		}
		if err != nil {
			return err
		}
		if roleText != "user" {
			return fmt.Errorf("can only rewind to a user message; message %d is not a user message", message)
		}
		// If the target row was folded by compaction, rewind from its active model-facing copy.
		live := message
		if active == 0 {
			if compacted == 0 {
				return errors.New("that message is no longer part of the session and cannot be rewound to")
			}
			err := tx.QueryRowContext(ctx, `SELECT id FROM messages WHERE session_id = ? AND message_uid = ? AND active = 1 ORDER BY id LIMIT 1`, id, uid).
				Scan(&live)
			if errors.Is(err, sql.ErrNoRows) {
				return errors.New("that message was summarized during compression and cannot be rewound to")
			}
			if err != nil {
				return err
			}
		}
		rewound, err := takeBack(ctx, tx, id, message, live)
		if err != nil {
			return err
		}
		count = len(rewound)
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET rewind_count = rewind_count + 1 WHERE id = ?`, id); err != nil {
			return err
		}
		// Keep notes created after rewound messages by re-attaching them after the last remaining message.
		if err := keepNotes(ctx, tx, id, live); err != nil {
			return err
		}
		return recount(ctx, tx, id)
	})
	if err == nil {
		s.changed(id)
	}
	return count, err
}

// takeBack deactivates active rows from live onward and clears compacted flags from
// target's display slot onward, returning the deactivated active IDs in order.
func takeBack(ctx context.Context, tx *sql.Tx, id string, target, live int64) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM messages WHERE session_id = ? AND active = 1 AND id >= ? ORDER BY id`, id, live)
	if err != nil {
		return nil, err
	}
	rewound, err := collectIDs(rows)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE messages SET active = 0 WHERE session_id = ? AND active = 1 AND id >= ?`, id, live); err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE messages SET compacted = 0 WHERE session_id = ?1 AND active = 0 AND compacted = 1
		AND COALESCE(display_slot, id) >= (SELECT COALESCE(target.display_slot, target.id) FROM messages target WHERE target.id = ?2)`, id, target)
	return rewound, err
}

func (s *store) PlanRewind(ctx context.Context, id string, ordinal int, ask sessions.RewindAsk) (sessions.RewindPlan, error) {
	var durable []*sessionsv1.Message
	// Active rows match the model view, giving both history and expected active IDs in one read.
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		var err error
		durable, err = messages(ctx, db, id, sessions.Model)
		return err
	})
	if err != nil {
		return sessions.RewindPlan{}, err
	}
	return planRewind(id, ordinal, ask, durable)
}

// planRewind resolves the target turn and history prefix for ordinal over active
// model messages; negative ordinals clamp to the oldest turn.
func planRewind(id string, ordinal int, ask sessions.RewindAsk, durable []*sessionsv1.Message) (sessions.RewindPlan, error) {
	active := make([]int64, len(durable))
	for i, m := range durable {
		active[i] = m.GetId()
	}
	users := turnPlaces(durable)
	if ordinal < 0 {
		ordinal = max(len(users)+ordinal, 0)
	}
	if ordinal >= len(users) {
		return sessions.RewindPlan{}, sessions.ErrRewindTarget
	}
	target := durable[users[ordinal]]
	stored, live := historyBefore(durable, users[ordinal])
	scaffold, _ := turnOf(target)
	if ask.Composite && scaffold == nil {
		return sessions.RewindPlan{}, sessions.ErrRewindTarget
	}
	prefix := stored
	if ask.Warm != nil {
		warm := heldHistory(ask.Warm)
		places := turnPlaces(warm)
		if len(places) != len(users) {
			return sessions.RewindPlan{}, &fault.RewindRefused{Session: id, Reason: fault.RewindHistoryChanged}
		}
		var held *sessionsv1.Message
		prefix, held = historyBefore(warm, places[ordinal])
		if loadedText(held) != loadedText(live) {
			return sessions.RewindPlan{}, &fault.RewindRefused{Session: id, Reason: fault.RewindHistoryChanged}
		}
	}
	text := live.GetText()
	if ask.Retryable {
		var err error
		if text, err = retryText(live); err != nil {
			return sessions.RewindPlan{}, err
		}
	}
	if target.GetId() <= 0 {
		return sessions.RewindPlan{}, &fault.RewindRefused{Session: id, Reason: fault.RewindTargetUnidentified}
	}
	return sessions.RewindPlan{Target: target.GetId(), Active: active, Text: loadedText(live), Scaffold: scaffold, Prefix: prefix, Durable: stored,
		Live: live, LiveText: text, Users: users, Ordinal: ordinal}, nil
}

func (s *store) RewindTurn(ctx context.Context, id string, ordinal int, ask sessions.RewindAsk) (sessions.TurnRewind, error) {
	plan, err := s.PlanRewind(ctx, id, ordinal, ask)
	if err != nil {
		return sessions.TurnRewind{}, err
	}
	keep := plan.Scaffold != nil
	var rewound []int64
	var kept *sessionsv1.Message
	err = s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		var err error
		rewound, kept, err = s.rewindIn(ctx, tx, id, plan, keep)
		return err
	})
	if err != nil {
		return sessions.TurnRewind{}, err
	}
	s.changed(id)
	prefix, durable := plan.Prefix, plan.Durable
	if keep {
		if kept.GetId() <= 0 || len(durable) == 0 {
			return sessions.TurnRewind{}, &fault.RewindRefused{Session: id, Reason: fault.RewindHandoffLost}
		}
		// Replace the ending handoff with the newly persisted row so its ID, UID, time, and version are current.
		durable[len(durable)-1] = kept
		if ask.Warm != nil {
			warm := heldHistory(ask.Warm)
			if handoff, _ := turnOf(warm[turnPlaces(warm)[plan.Ordinal]]); handoff != nil {
				prefix[len(prefix)-1] = contexts.Copy(kept)
			} else {
				prefix = append(prefix, contexts.Copy(kept))
			}
		}
	}
	if ask.Adopt && ask.Warm != nil && len(prefix) == len(durable) && sameHistory(prefix, durable) {
		// Preserve the caller's warm message pointers while adopting stored IDs and UIDs.
		for i, m := range prefix {
			if stored := durable[i]; stored.GetId() > 0 {
				m.Id = stored.GetId()
			}
			if uid := durable[i].GetUid(); uid != "" {
				m.Uid = uid
			}
		}
	}
	return sessions.TurnRewind{Prefix: prefix, Live: plan.Live, LiveText: plan.LiveText, Rewound: len(rewound), Undone: len(plan.Users) - plan.Ordinal},
		nil
}

// rewindIn executes a planned turn rewind inside tx after verifying guards, active
// row IDs, and target text, optionally preserving a summary handoff row.
func (s *store) rewindIn(ctx context.Context, tx *sql.Tx, id string, plan sessions.RewindPlan, keep bool) ([]int64, *sessionsv1.Message, error) {
	changed := &fault.RewindRefused{Session: id, Reason: fault.RewindHistoryChanged,
		Text: "Active session messages changed before the rewind could be saved; nothing was rewound. Try again."}
	if err := s.turnGuards(ctx, tx, id, true); err != nil {
		// Treat a deleted session as a changed active-row set rather than missing.
		if errors.Is(err, sessions.ErrNotFound) {
			return nil, nil, changed
		}
		return nil, nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id FROM messages WHERE session_id = ? AND active = 1 ORDER BY id`, id)
	if err != nil {
		return nil, nil, err
	}
	active, err := collectIDs(rows)
	if err != nil {
		return nil, nil, err
	}
	if !slices.Equal(active, plan.Active) {
		return nil, nil, changed
	}
	target, err := scanMessage(tx.QueryRowContext(ctx, `SELECT `+messageColumns+` FROM messages WHERE id = ? AND session_id = ? AND active = 1`,
		plan.Target, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, sessions.ErrRewindTarget
	}
	if err != nil {
		return nil, nil, err
	}
	handoff, turn := turnOf(target)
	switch {
	case turn == nil:
		return nil, nil, sessions.ErrRewindTarget
	case loadedText(turn) != plan.Text:
		return nil, nil, &fault.RewindRefused{Session: id, Reason: fault.RewindTargetChanged}
	case keep && handoff == nil:
		return nil, nil, sessions.ErrRewindTarget
	}
	rewound, err := takeBack(ctx, tx, id, target.GetId(), target.GetId())
	if err != nil {
		return nil, nil, err
	}
	var kept *sessionsv1.Message
	if keep {
		if err := insert(ctx, tx, id, handoff); err != nil {
			return nil, nil, err
		}
		kept = handoff
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET rewind_count = rewind_count + 1 WHERE id = ?`, id); err != nil {
		return nil, nil, err
	}
	if err := keepNotes(ctx, tx, id, target.GetId()); err != nil {
		return nil, nil, err
	}
	return rewound, kept, recount(ctx, tx, id)
}

// turnOf extracts the model-only summary handoff and clean user turn from a
// stored user row, restoring any withheld typed prompt.
func turnOf(m *sessionsv1.Message) (handoff, turn *sessionsv1.Message) {
	if m == nil || m.GetRole() != sessionsv1.Role_ROLE_USER {
		return nil, nil
	}
	display := m.GetDisplay()
	switch {
	case contexts.IsSummary(m):
		handoff = &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: contexts.HandoffOnly(contexts.Text(m)), Summary: true, ModelOnly: true,
			Display: "hidden", Time: m.GetTime(), DataUse: slices.Clone(m.GetDataUse())}
		if display != "" && display != "hidden" {
			return handoff, nil
		}
		if turn = contexts.Unwrap(m); turn == nil {
			return handoff, nil
		}
		turn.Text, turn.Id, turn.Version = contexts.Text(turn), 0, ""
	case display != "" && display != "steer":
		return nil, nil
	default:
		turn = contexts.Copy(m)
	}
	turn.Sent, turn.Carriers, turn.Display, turn.Summary, turn.Absorbed, turn.DataUse = "", nil, "", false, nil, nil
	if typed := turn.GetWithheld(); typed != "" {
		turn.Text = typed
	}
	turn.Withheld, turn.Category = "", ""
	if !contexts.RealUser(turn) {
		return handoff, nil
	}
	return handoff, turn
}

// turnPlaces returns the indices of user turns in history, oldest first.
func turnPlaces(history []*sessionsv1.Message) []int {
	var places []int
	for i, m := range history {
		if _, turn := turnOf(m); turn != nil {
			places = append(places, i)
		}
	}
	return places
}

// historyBefore returns a copy of history before place, appending handoff if the turn is a summary carrier.
func historyBefore(history []*sessionsv1.Message, place int) ([]*sessionsv1.Message, *sessionsv1.Message) {
	handoff, turn := turnOf(history[place])
	prefix := make([]*sessionsv1.Message, 0, place+1)
	for _, m := range history[:place] {
		prefix = append(prefix, contexts.Copy(m))
	}
	if handoff != nil {
		prefix = append(prefix, handoff)
	}
	return prefix, turn
}

// heldHistory filters out nil and removed messages from a caller's warm history.
func heldHistory(warm []*sessionsv1.Message) []*sessionsv1.Message {
	var out []*sessionsv1.Message
	for _, m := range warm {
		if m != nil && !m.GetRemoved() {
			out = append(out, m)
		}
	}
	return out
}

// sameHistory reports whether held and stored match in role, display presence, and loaded text.
func sameHistory(held, stored []*sessionsv1.Message) bool {
	for i, m := range held {
		other := stored[i]
		if m.GetRole() != other.GetRole() || (m.GetDisplay() != "") != (other.GetDisplay() != "") || loadedText(m) != loadedText(other) {
			return false
		}
	}
	return true
}

// retryText returns the raw text to resend for turn, rejecting media-only or empty turns.
func retryText(turn *sessionsv1.Message) (string, error) {
	if len(turn.GetMedia()) > 0 {
		return "", fault.Refuse(fault.ReasonInvalidParams, "retry", "turn contains images or video, which cannot be resent on retry")
	}
	if strings.TrimSpace(turn.GetText()) == "" {
		return "", fault.Refuse(fault.ReasonInvalidParams, "retry", "turn has no text to resend")
	}
	return turn.GetText(), nil
}
