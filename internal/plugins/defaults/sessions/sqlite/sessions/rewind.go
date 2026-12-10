package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

func (s *store) Retract(ctx context.Context, id, platform, text string, reworded map[string]string) ([]*sessionsv1.Message, error) {
	var changed []int64
	// touched lists the sessions with changed rows: this session and every session with a changed copy. The change feed notifies their
	// watchers
	var touched []string
	// found runs a query for session rows and returns their ids and their non-empty uids. A copy in any session has the same uid as its
	// original row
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
	// apply runs a change on the rows by id, regardless of their uids, and then on every copy stored under the same uids. It adds each
	// session with a changed copy to touched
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
		// The change reaches a copy only in a session that no other live process runs, and this transaction checks each session. A session
		// that another process runs keeps its copy because only that process writes the session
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
		// The update leaves out the rows changed above, because a second replace on a row would change its text again when the new words
		// contain the old words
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
			// A message that delivered several steers at once stores every steer id, one id per line
			ids, uids, err := found(tx, `SELECT id, message_uid FROM messages WHERE session_id = ? AND role = 'user' AND platform_message_id IS NOT NULL
				AND instr(char(10) || platform_message_id || char(10), char(10) || ? || char(10)) > 0`, id, platform)
			if err != nil {
				return err
			}
			// What the user typed of a message a hook withheld and the typed ask go with the rest of what the message said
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
			// A typed ask names the text it was taken from, so a text the reword changes loses it, as a repair's new text does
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
		// The guards of a write a turn makes, as upstream's rewind_to_message runs them: a session a summary ended, another holder's live
		// summary lock and a live turn lease on the conversation refuse before anything is read, and a stale lock or lease is removed
		if err := s.turnGuards(ctx, tx, id, true); err != nil {
			return err
		}
		var roleText, uid string
		var active, compacted int
		err := tx.QueryRowContext(ctx, `SELECT role, active, compacted, message_uid FROM messages WHERE id = ? AND session_id = ?`, message, id).
			Scan(&roleText, &active, &compacted, &uid)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("The session %s has no message %d to go back to.", id, message)
		}
		if err != nil {
			return err
		}
		if roleText != "user" {
			return fmt.Errorf("The session can go back only to a message you sent, and you did not send message %d.", message)
		}
		// The target can be the row the user saw, which a compaction folded, and then the rewind starts at the copy it left for the model
		live := message
		if active == 0 {
			if compacted == 0 {
				return errors.New("That message is no longer part of the session, so the session can't go back to it.")
			}
			err := tx.QueryRowContext(ctx, `SELECT id FROM messages WHERE session_id = ? AND message_uid = ? AND active = 1 ORDER BY id LIMIT 1`, id, uid).
				Scan(&live)
			if errors.Is(err, sql.ErrNoRows) {
				return errors.New("This message was summarized when the session was compressed, so the session can't be rewound to it.")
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
		// The notices shown after the messages taken back stay, placed after the last message kept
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

// takeBack marks rewound, in the transaction, the message of the target row and everything after it. The active rows go by id from the
// live row on, because the model reads the rows in id order and a shortened row keeps its place for it. The folded rows go by place, every
// one whose slot is at or after the slot of the target, because a twin that keeps a pruned body and a row a compaction folded show their
// message at the place where the session first stored it, which can come long before their own id. It returns the ids of the active rows
// it rewound, in order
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
	// The active rows are the rows the model reads, so one read gives the history and the active ids the write holds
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

// planRewind makes the checks of a user turn rewind over the active rows of the session, which the model reads in id order. The turns are
// the rows a user sent, counted the way the history a run holds counts them, where two user rows in a row stay two turns. A negative
// ordinal counts back from the newest turn and stops at the oldest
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
		// The handoff the history ends with is the row the write stored, with its id, uid, time and version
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
		// The history the caller holds keeps its own messages and takes the stored identities, so a client names the rows that follow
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

// rewindIn is the write of a planned user turn rewind, in the transaction: the guards of a write a turn makes and the leases on the
// session, the active ids and the target text that the plan read, and then the rewind of the target and every later row, the rewind count
// and the notices. With keep, the handoff of the summary carrier that the target is stays as a new hidden row the model reads, which it
// returns. It returns the ids of the active rows it rewound
func (s *store) rewindIn(ctx context.Context, tx *sql.Tx, id string, plan sessions.RewindPlan, keep bool) ([]int64, *sessionsv1.Message, error) {
	changed := &fault.RewindRefused{Session: id, Reason: fault.RewindHistoryChanged,
		Text: "The active messages of the session changed before the rewind could be saved, so nothing was rewound. Try again."}
	if err := s.turnGuards(ctx, tx, id, true); err != nil {
		// A session removed since the plan read it holds none of the active rows the plan holds, so it refuses the way those rows do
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

// turnOf splits a stored user row into the handoff a summary carrier keeps for the model and the turn the user sent, either of them nil.
// The handoff of a carrier is a hidden, model-only summary row with the carrier's time that holds the handoff alone, through its end
// marker, and the carrier's data use, which the summary it holds carries. The turn of a carrier is what it says besides the handoff, unless
// a display kind other than hidden marks the carrier as a row icebath wrote. Any other user row is a turn when it has no display kind or
// the steer kind. A turn is a copy as the user sent it: without a display kind, a text sent in place of its own, a provider record, a data
// use or a category, and without a row id when it came out of a carrier. The text of a message a pre_llm_call hook withheld is what the
// user typed in place of the stand-in text the row keeps, so a retry sends the ask again for the hook to decide and an undo gives it back,
// never the stand-in (upstream typed_prompt_content). It must carry something to act on that icebath did not write itself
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

// turnPlaces returns the places in the history of the turns a user sent, oldest first
func turnPlaces(history []*sessionsv1.Message) []int {
	var places []int
	for i, m := range history {
		if _, turn := turnOf(m); turn != nil {
			places = append(places, i)
		}
	}
	return places
}

// historyBefore returns the history before the turn at the place, copied, ending with the handoff when the turn is a summary carrier, and
// the turn as the user sent it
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

// heldHistory returns the history a caller holds without the messages the model never reads from the transcript: missing ones and those a
// rewind took back
func heldHistory(warm []*sessionsv1.Message) []*sessionsv1.Message {
	var out []*sessionsv1.Message
	for _, m := range warm {
		if m != nil && !m.GetRemoved() {
			out = append(out, m)
		}
	}
	return out
}

// sameHistory reports whether two histories hold the same messages in order: the same role, a display kind on both or on neither, and
// the same text as a load reads it
func sameHistory(held, stored []*sessionsv1.Message) bool {
	for i, m := range held {
		other := stored[i]
		if m.GetRole() != other.GetRole() || (m.GetDisplay() != "") != (other.GetDisplay() != "") || loadedText(m) != loadedText(other) {
			return false
		}
	}
	return true
}

// retryText returns the text a retry sends again for the turn: its text as stored, byte for byte. A turn with images or video can't be
// sent again from its text, and neither can a turn without text, so either is an invalid_params refusal before anything is written
func retryText(turn *sessionsv1.Message) (string, error) {
	if len(turn.GetMedia()) > 0 {
		return "", fault.Refuse(fault.ReasonInvalidParams, "retry", "the turn carries images or video, which a retry can't send again")
	}
	if strings.TrimSpace(turn.GetText()) == "" {
		return "", fault.Refuse(fault.ReasonInvalidParams, "retry", "the turn has no text to send again")
	}
	return turn.GetText(), nil
}
