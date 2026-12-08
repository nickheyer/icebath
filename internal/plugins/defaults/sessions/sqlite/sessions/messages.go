package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const messageColumns = `id, role, COALESCE(content, ''), COALESCE(tool_calls, ''), COALESCE(tool_call_id, ''), COALESCE(tool_name, ''), timestamp,
	COALESCE(token_count, 0), COALESCE(finish_reason, ''), COALESCE(reasoning, ''), failed, payload, active, compacted, summary, COALESCE(api_content, ''),
	COALESCE(display_kind, ''), model_only, message_uid, COALESCE(absorbed_message_uids, ''), COALESCE(platform_message_id, '')`

var roles = map[sessionsv1.Role]string{
	sessionsv1.Role_ROLE_USER:      "user",
	sessionsv1.Role_ROLE_ASSISTANT: "assistant",
	sessionsv1.Role_ROLE_TOOL:      "tool",
	sessionsv1.Role_ROLE_SYSTEM:    "system",
}

func role(text string) sessionsv1.Role {
	for value, name := range roles {
		if name == text {
			return value
		}
	}
	return sessionsv1.Role_ROLE_UNSPECIFIED
}

// Tool call as stored, in the shape providers send it
type storedCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

func scanMessage(row scanner) (*sessionsv1.Message, error) {
	m := &sessionsv1.Message{}
	var roleText, calls, absorbed string
	var at float64
	var payload []byte
	var failed, compacted, summary, modelOnly int
	var active int
	if err := row.Scan(&m.Id, &roleText, &m.Text, &calls, &m.ToolCallId, &m.ToolName, &at, &m.Tokens, &m.FinishReason, &m.Reasoning, &failed, &payload,
		&active, &compacted, &summary, &m.Sent, &m.Display, &modelOnly, &m.Uid, &absorbed, &m.PlatformId); err != nil {
		return nil, err
	}
	m.Removed = active == 0 && compacted == 0
	m.Role, m.Time = role(roleText), timestamppb.New(fromSeconds(at))
	m.Failed, m.Compacted, m.Summary, m.ModelOnly = failed != 0, compacted != 0, summary != 0, modelOnly != 0
	m.ToolCalls = decodeCalls(calls)
	if absorbed != "" {
		json.Unmarshal([]byte(absorbed), &m.Absorbed)
	}
	if len(payload) > 0 {
		var extra sessionsv1.Message
		if err := proto.Unmarshal(payload, &extra); err != nil {
			return nil, err
		}
		m.Carriers, m.Media, m.Shown, m.Attachments = extra.GetCarriers(), extra.GetMedia(), extra.GetShown(), extra.GetAttachments()
		m.Spent, m.Injections = extra.GetSpent(), extra.GetInjections()
	}
	return m, nil
}

// Tool calls of a message as stored, none for none or for text that is no list of calls
func decodeCalls(calls string) []*sessionsv1.ToolCall {
	if calls == "" {
		return nil
	}
	var stored []storedCall
	if json.Unmarshal([]byte(calls), &stored) != nil {
		return nil
	}
	var out []*sessionsv1.ToolCall
	for _, call := range stored {
		out = append(out, &sessionsv1.ToolCall{Id: call.ID, Name: call.Function.Name, Arguments: call.Function.Arguments})
	}
	return out
}

// Visibility of the messages a view reads
func visible(view sessions.View) string {
	switch view {
	case sessions.Display:
		return " AND (active = 1 OR compacted = 1) AND model_only = 0"
	case sessions.All:
		return ""
	}
	return " AND active = 1"
}

func (s *store) Messages(ctx context.Context, id string, view sessions.View) ([]*sessionsv1.Message, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return messages(ctx, db, id, view)
}

func messages(ctx context.Context, q querier, id string, view sessions.View) ([]*sessionsv1.Message, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+messageColumns+` FROM messages WHERE session_id = ?`+visible(view)+` ORDER BY id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*sessionsv1.Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Counts the calls of the messages Messages reads for Display, reading only their calls, every session in one query for each group of ids
func (s *store) ToolCalls(ctx context.Context, ids []string) (map[string]int64, int, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer done()
	calls := map[string]int64{}
	for _, group := range chunks(ids) {
		rows, err := db.QueryContext(ctx, `SELECT tool_calls FROM messages WHERE session_id IN (`+marks(len(group))+`)`+visible(sessions.Display)+
			` AND tool_calls IS NOT NULL AND tool_calls <> ''`, strings2any(group)...)
		if err != nil {
			return nil, 0, err
		}
		lists, err := collect(rows)
		if err != nil {
			return nil, 0, err
		}
		for _, stored := range lists {
			for _, call := range decodeCalls(stored) {
				calls[call.GetName()]++
			}
		}
	}
	return calls, len(ids), nil
}

// Reads only the columns tool traffic needs, the text of tool results alone among them, along the index of the session's messages by id
func (s *store) ToolTraffic(ctx context.Context, id string, after int64) ([]*sessionsv1.Message, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT id, role, CASE WHEN role = 'tool' THEN COALESCE(content, '') ELSE '' END, COALESCE(tool_calls, ''),
		COALESCE(tool_call_id, ''), timestamp FROM messages WHERE session_id = ? AND id > ?
		AND (role = 'tool' OR role = 'assistant' AND tool_calls IS NOT NULL AND tool_calls <> '') ORDER BY id`, id, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*sessionsv1.Message
	for rows.Next() {
		m := &sessionsv1.Message{}
		var roleText, calls string
		var at float64
		if err := rows.Scan(&m.Id, &roleText, &m.Text, &calls, &m.ToolCallId, &at); err != nil {
			return nil, err
		}
		m.Role, m.Time, m.ToolCalls = role(roleText), timestamppb.New(fromSeconds(at)), decodeCalls(calls)
		out = append(out, m)
	}
	return out, rows.Err()
}

// Counts the messages Messages reads for Display from the index of what a user sees, reading none of them
func (s *store) Shown(ctx context.Context, id string) (int, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return 0, err
	}
	defer done()
	var n int
	err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE session_id = ?`+visible(sessions.Display), id).Scan(&n)
	return n, err
}

// Reads the count the triggers keep of the session's messages, the newest of them from the index of its messages by id and the revision the
// triggers move on every edit, in one read
func (s *store) TranscriptMark(ctx context.Context, id string) (int64, int64, int64, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return 0, 0, 0, err
	}
	defer done()
	var count, last, revision int64
	err = db.QueryRowContext(ctx, `SELECT stored_messages, COALESCE((SELECT MAX(id) FROM messages WHERE session_id = ?1), 0), transcript_revision
		FROM sessions WHERE id = ?1`, id).Scan(&count, &last, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, 0, sessions.ErrNotFound
	}
	return count, last, revision, err
}

// Reads the newest message of each session from the index of its messages by id, a step down it for each, every session in one query for
// each group of ids
func (s *store) Heads(ctx context.Context, ids []string) (map[string]int64, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	heads := map[string]int64{}
	for _, group := range chunks(ids) {
		rows, err := db.QueryContext(ctx, `WITH asked(id) AS (VALUES `+strings.TrimSuffix(strings.Repeat("(?), ", len(group)), ", ")+`)
			SELECT asked.id, (SELECT MAX(m.id) FROM messages m WHERE m.session_id = asked.id) FROM asked`, strings2any(group)...)
		if err != nil {
			return nil, err
		}
		err = func() error {
			defer rows.Close()
			for rows.Next() {
				var id string
				var head sql.NullInt64
				if err := rows.Scan(&id, &head); err != nil {
					return err
				}
				if head.Valid {
					heads[id] = head.Int64
				}
			}
			return rows.Err()
		}()
		if err != nil {
			return nil, err
		}
	}
	return heads, nil
}

func (s *store) Append(ctx context.Context, id string, list ...*sessionsv1.Message) error {
	if len(list) == 0 {
		return nil
	}
	err := s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx, id, true); err != nil {
			return err
		}
		var reason sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT end_reason FROM sessions WHERE id = ?`, id).Scan(&reason); err != nil {
			return err
		}
		if reason.String == sessions.EndCompression {
			return fmt.Errorf("The session %s was summarized into a new session, so nothing more is saved to it. Go on in the new session.", id)
		}
		calls := 0
		for _, m := range list {
			if err := insert(ctx, tx, id, m); err != nil {
				return err
			}
			calls += len(m.GetToolCalls())
		}
		// A session a person left goes on again once something is said in it
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET message_count = message_count + ?, tool_call_count = tool_call_count + ?,
			last_activity_at = MAX(COALESCE(last_activity_at, 0), ?), ended_at = NULL, end_reason = NULL WHERE id = ?`, len(list), calls, now(), id)
		return err
	})
	if err == nil {
		s.changed(id)
	}
	return err
}

// Stores one message of the session, giving it its id, time and uid
func insert(ctx context.Context, q querier, id string, m *sessionsv1.Message) error {
	var calls any
	if len(m.GetToolCalls()) > 0 {
		stored := make([]storedCall, len(m.GetToolCalls()))
		for i, call := range m.GetToolCalls() {
			stored[i].ID, stored[i].Type = call.GetId(), "function"
			stored[i].Function.Name, stored[i].Function.Arguments = call.GetName(), call.GetArguments()
		}
		data, err := json.Marshal(stored)
		if err != nil {
			return err
		}
		calls = string(data)
	}
	var payload []byte
	if len(m.GetCarriers()) > 0 || len(m.GetMedia()) > 0 || m.GetShown() != "" || len(m.GetAttachments()) > 0 || m.GetSpent() != nil ||
		len(m.GetInjections()) > 0 {
		var err error
		if payload, err = proto.Marshal(&sessionsv1.Message{Carriers: m.GetCarriers(), Media: m.GetMedia(), Shown: m.GetShown(),
			Attachments: m.GetAttachments(), Spent: m.GetSpent(), Injections: m.GetInjections()}); err != nil {
			return err
		}
	}
	var absorbed any
	if len(m.GetAbsorbed()) > 0 {
		data, err := json.Marshal(m.GetAbsorbed())
		if err != nil {
			return err
		}
		absorbed = string(data)
	}
	at := now()
	if m.GetTime() != nil {
		at = seconds(m.GetTime().AsTime())
	}
	if m.Uid == "" {
		m.Uid = strs.Random(16)
	}
	content := strings.ToValidUTF8(m.GetText(), "�")
	result, err := q.ExecContext(ctx, `INSERT INTO messages (session_id, role, content, tool_calls, tool_call_id, tool_name, timestamp, token_count,
		finish_reason, reasoning, failed, payload, active, compacted, summary, api_content, display_kind, model_only, message_uid, absorbed_message_uids,
		platform_message_id) VALUES (?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, NULLIF(?, 0), NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?, ?, NULLIF(?, ''),
		NULLIF(?, ''), ?, ?, ?, NULLIF(?, ''))`,
		id, roles[m.GetRole()], content, calls, m.GetToolCallId(), m.GetToolName(), at, m.GetTokens(), m.GetFinishReason(), m.GetReasoning(),
		boolInt(m.GetFailed()), payload, boolInt(!m.GetCompacted() && !m.GetRemoved()), boolInt(m.GetCompacted()), boolInt(m.GetSummary()), m.GetSent(), m.GetDisplay(),
		boolInt(m.GetModelOnly()), m.GetUid(), absorbed, m.GetPlatformId())
	if err != nil {
		return err
	}
	if m.Id, err = result.LastInsertId(); err != nil {
		return err
	}
	m.Time = timestamppb.New(fromSeconds(at))
	return nil
}

func (s *store) Retract(ctx context.Context, id, platform, text string, reworded map[string]string) ([]*sessionsv1.Message, error) {
	var changed []int64
	// Sessions that hold what changed, this one and those a copy of it is in, which their watchers are told of
	var touched []string
	// The rows of the session a query names, with the uids copies of them are stored under in any session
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
	// Runs a change on the rows themselves, whatever became of their uids, and then on every copy stored under the same uid, noting the
	// sessions the copies are in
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
		// A copy is changed only in a session no other live process runs, each checked in this transaction. One another process runs keeps
		// its copy, as that process alone writes it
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
		// The rows changed above are left out, as a replace run on a row twice would change its text again where the new words hold the old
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
			// A message that delivered several steers at once holds the id of each, one to a line
			ids, uids, err := found(tx, `SELECT id, message_uid FROM messages WHERE session_id = ? AND role = 'user' AND platform_message_id IS NOT NULL
				AND instr(char(10) || platform_message_id || char(10), char(10) || ? || char(10)) > 0`, id, platform)
			if err != nil {
				return err
			}
			if err := apply(tx, `content = ?, api_content = NULL, payload = NULL`, []any{strings.ToValidUTF8(text, "�")}, ids, uids); err != nil {
				return err
			}
			changed = append(changed, ids...)
		}
		for _, old := range slices.Sorted(maps.Keys(reworded)) {
			if old == "" {
				continue
			}
			ids, uids, err := found(tx, `SELECT id, message_uid FROM messages WHERE session_id = ? AND role = 'user'
				AND (instr(COALESCE(content, ''), ?) > 0 OR instr(COALESCE(api_content, ''), ?) > 0)`, id, old, old)
			if err != nil {
				return err
			}
			to := strings.ToValidUTF8(reworded[old], "�")
			if err := apply(tx, `content = replace(content, ?, ?), api_content = replace(api_content, ?, ?)`, []any{old, to, old, to}, ids, uids); err != nil {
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
		if err := s.check(ctx, tx, id, true); err != nil {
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
			return fmt.Errorf("The session can go back only to a message you sent, and message %d is not one.", message)
		}
		// The message as the user saw it, the first stored under its uid, and the copy compaction left of it for the model
		origin := message
		var first sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT MIN(id) FROM messages WHERE session_id = ? AND message_uid = ? AND compacted = 1`, id, uid).
			Scan(&first); err != nil {
			return err
		}
		if first.Valid && first.Int64 < origin {
			origin = first.Int64
		}
		if active == 0 {
			if compacted == 0 {
				return errors.New("That message is no longer part of the session, so the session can't go back to it.")
			}
			var live int64
			err := tx.QueryRowContext(ctx, `SELECT id FROM messages WHERE session_id = ? AND message_uid = ? AND active = 1 ORDER BY id LIMIT 1`, id, uid).
				Scan(&live)
			if errors.Is(err, sql.ErrNoRows) {
				return errors.New("This message was summarized when the session was compressed, so the session can't be rewound to it.")
			}
			if err != nil {
				return err
			}
			message = live
		}
		result, err := tx.ExecContext(ctx, `UPDATE messages SET active = 0 WHERE session_id = ? AND id >= ? AND active = 1`, id, message)
		if err != nil {
			return err
		}
		n, _ := result.RowsAffected()
		count = int(n)
		// What the user still saw from the target on, the messages compaction folded away, goes with the copies of them
		if origin < message {
			if _, err := tx.ExecContext(ctx, `UPDATE messages SET compacted = 0 WHERE session_id = ? AND id >= ? AND compacted = 1 AND active = 0`,
				id, origin); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET rewind_count = rewind_count + 1 WHERE id = ?`, id); err != nil {
			return err
		}
		// The notices shown after the messages taken back stay, placed after the last message kept
		if _, err := tx.ExecContext(ctx, `UPDATE session_notes SET after_id = ? WHERE session_id = ? AND after_id >= ?`, message-1, id,
			message); err != nil {
			return err
		}
		return recount(ctx, tx, id)
	})
	if err == nil {
		s.changed(id)
	}
	return count, err
}

func (s *store) Note(ctx context.Context, id string, after int64, text string) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx, id, true); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO session_notes (session_id, after_id, text, created_at) VALUES (?, ?, ?, ?)`, id, after, text,
			now())
		return err
	})
	if err == nil {
		s.changed(id)
	}
	return err
}

func (s *store) KeepDelegation(ctx context.Context, kept sessions.KeptDelegation) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		var found int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, kept.Session).Scan(&found)
		if errors.Is(err, sql.ErrNoRows) {
			return sessions.ErrNotFound
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO session_delegations (delegation_id, session_id, started_by, completed_at, failed, record_json)
			VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (delegation_id) DO UPDATE SET session_id = excluded.session_id, started_by = excluded.started_by,
			completed_at = excluded.completed_at, failed = excluded.failed, record_json = excluded.record_json`, kept.ID, kept.Session, kept.By,
			seconds(kept.Completed), boolInt(kept.Failed), string(kept.Record))
		return err
	})
}

func (s *store) KeptDelegations(ctx context.Context, filter sessions.DelegationFilter) ([][]byte, error) {
	if len(filter.Sessions) == 0 {
		return nil, nil
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	// A delegation stays under the session that started it, so a conversation's records are read from each of its sessions
	ids, err := lineage(ctx, db, filter.Sessions...)
	if err != nil {
		return nil, err
	}
	type kept struct {
		completed float64
		id        string
		record    []byte
	}
	var found []kept
	for _, chunk := range chunks(ids) {
		where, args := `session_id IN (`+marks(len(chunk))+`)`, strings2any(chunk)
		if filter.By != "" {
			where, args = where+` AND started_by = ?`, append(args, filter.By)
		}
		if filter.Failed {
			where += ` AND failed = 1`
		}
		rows, err := db.QueryContext(ctx, `SELECT completed_at, delegation_id, record_json FROM session_delegations WHERE `+where, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var k kept
			var record string
			if err := rows.Scan(&k.completed, &k.id, &record); err != nil {
				rows.Close()
				return nil, err
			}
			k.record = []byte(record)
			found = append(found, k)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	slices.SortFunc(found, func(x, y kept) int { return cmp.Or(cmp.Compare(x.completed, y.completed), strings.Compare(x.id, y.id)) })
	out := make([][]byte, len(found))
	for i, k := range found {
		out[i] = k.record
	}
	return out, nil
}

func (s *store) Notes(ctx context.Context, id string) ([]sessions.Note, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT after_id, text FROM session_notes WHERE session_id = ? ORDER BY seq`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sessions.Note
	for rows.Next() {
		var note sessions.Note
		if err := rows.Scan(&note.After, &note.Text); err != nil {
			return nil, err
		}
		out = append(out, note)
	}
	return out, rows.Err()
}

// Messages of the session as a user sees them around the one given, those taken back and those only the model saw left out as a search
// leaves them out, the one given among them only when a user sees it too, which a summary only the model reads is not. An empty window
// when the message is not of the session
func (s *store) Around(ctx context.Context, id string, message int64, window, bookend int, keep []sessionsv1.Role) (sessions.Window, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return sessions.Window{}, err
	}
	defer done()
	shown := visible(sessions.Display)
	var found int
	err = db.QueryRowContext(ctx, `SELECT 1 FROM messages WHERE id = ? AND session_id = ?`, message, id).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return sessions.Window{}, nil
	}
	if err != nil {
		return sessions.Window{}, err
	}
	window = max(window, 0)
	before, err := query(ctx, db, `SELECT `+messageColumns+` FROM messages WHERE session_id = ? AND id <= ?`+shown+` ORDER BY id DESC LIMIT ?`, id, message,
		window+1)
	if err != nil {
		return sessions.Window{}, err
	}
	after, err := query(ctx, db, `SELECT `+messageColumns+` FROM messages WHERE session_id = ? AND id > ?`+shown+` ORDER BY id LIMIT ?`, id, message, window)
	if err != nil {
		return sessions.Window{}, err
	}
	out := sessions.Window{After: len(after)}
	// The window holds as many messages before the one given as after it, the one given counted apart when a user sees it
	if len(before) > 0 && before[0].GetId() == message {
		out.Before = len(before) - 1
	} else {
		before = before[:min(len(before), window)]
		out.Before = len(before)
	}
	reverse(before)
	all := append(before, after...)
	for _, m := range all {
		if keep == nil || m.GetId() == message || slices.Contains(keep, m.GetRole()) {
			out.Messages = append(out.Messages, m)
		}
	}
	if bookend <= 0 || len(all) == 0 {
		return out, nil
	}
	clause, args := "", []any{}
	if keep != nil {
		names := make([]string, len(keep))
		for i, r := range keep {
			names[i] = roles[r]
		}
		clause, args = " AND role IN ("+marks(len(names))+")", strings2any(names)
	}
	if out.Start, err = query(ctx, db, `SELECT `+messageColumns+` FROM messages WHERE session_id = ? AND id < ?`+clause+shown+
		` AND length(content) > 0 ORDER BY id LIMIT ?`, append(append([]any{id, all[0].GetId()}, args...), bookend)...); err != nil {
		return out, err
	}
	if out.End, err = query(ctx, db, `SELECT `+messageColumns+` FROM messages WHERE session_id = ? AND id > ?`+clause+shown+
		` AND length(content) > 0 ORDER BY id DESC LIMIT ?`, append(append([]any{id, all[len(all)-1].GetId()}, args...), bookend)...); err != nil {
		return out, err
	}
	reverse(out.End)
	return out, nil
}

func reverse(list []*sessionsv1.Message) {
	for i, j := 0, len(list)-1; i < j; i, j = i+1, j-1 {
		list[i], list[j] = list[j], list[i]
	}
}

func query(ctx context.Context, q querier, text string, args ...any) ([]*sessionsv1.Message, error) {
	rows, err := q.QueryContext(ctx, text, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*sessionsv1.Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *store) Prompts(ctx context.Context, id string, limit int) ([]*sessionsv1.Prompt, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT m.id, m.timestamp, COALESCE(m.content, ''), length(COALESCE(m.payload, '')) > 0,
		COALESCE((SELECT MAX(p.id) FROM messages p WHERE p.session_id = m.session_id AND p.active = 1 AND p.id < m.id), 0)
		FROM messages m WHERE m.session_id = ? AND m.role = 'user' AND m.active = 1 AND m.summary = 0
		AND (m.display_kind IS NULL OR m.display_kind = '' OR m.display_kind = 'steer') ORDER BY m.id DESC LIMIT ?`, id, limit*2+5)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*sessionsv1.Prompt
	for rows.Next() && len(out) < limit {
		var p sessionsv1.Prompt
		var at float64
		var content string
		if err := rows.Scan(&p.Id, &at, &content, &p.Media, &p.Through); err != nil {
			return nil, err
		}
		if sessions.IsSummary(content) {
			continue
		}
		p.Text = content
		if described, ok := sessions.DescribeSkill(content, " "); ok && described != "" {
			content = described
		}
		p.Preview = strs.Line(content)
		p.Time = timestamppb.New(fromSeconds(at))
		out = append(out, &p)
	}
	return out, rows.Err()
}

func (s *store) Export(ctx context.Context, request *sessionsv1.ExportRequest) ([]*sessionsv1.Transcript, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	filter := request.GetFilter()
	where, args := s.where(filter, true)
	if !filter.GetIncludeHidden() && len(filter.GetIds()) == 0 {
		where = append(where, "s.hidden = 0")
	}
	rows, err := db.QueryContext(ctx, `SELECT s.id FROM sessions s`+whereSQL(where)+` ORDER BY s.started_at`, args...)
	if err != nil {
		return nil, err
	}
	ids, err := collect(rows)
	if err != nil {
		return nil, err
	}
	if request.GetLineage() {
		var all []string
		for _, id := range ids {
			chain, err := chainOf(ctx, db, id)
			if err != nil {
				return nil, err
			}
			for _, member := range chain {
				if !slices.Contains(all, member) {
					all = append(all, member)
				}
			}
		}
		ids = all
	}
	var out []*sessionsv1.Transcript
	for _, id := range ids {
		session, err := get(ctx, db, id)
		if err != nil {
			return nil, err
		}
		list, err := messages(ctx, db, id, sessions.All)
		if err != nil {
			return nil, err
		}
		prompt, err := systemPrompt(ctx, db, id)
		if err != nil {
			return nil, err
		}
		offered, err := offeredTools(ctx, db, id)
		if err != nil {
			return nil, err
		}
		out = append(out, &sessionsv1.Transcript{Session: session, Messages: list, SystemPrompt: prompt, Tools: offered})
	}
	return out, nil
}

// Sessions of the conversation the session is in, oldest first
func chainOf(ctx context.Context, q querier, id string) ([]string, error) {
	return lineage(ctx, q, id)
}

func (s *store) Import(ctx context.Context, profile string, transcripts []*sessionsv1.Transcript) (*sessionsv1.ImportResponse, error) {
	out := &sessionsv1.ImportResponse{}
	err := s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		out.Ids, out.Skipped = nil, nil
		if err := mint(ctx, tx, transcripts, profile); err != nil {
			return err
		}
		for _, transcript := range sessions.ParentsFirst(transcripts) {
			session := transcript.GetSession()
			var found int
			err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, session.GetId()).Scan(&found)
			if err == nil {
				out.Skipped = append(out.Skipped, session.GetId())
				continue
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err := s.importSession(ctx, tx, transcript); err != nil {
				return fmt.Errorf("The session %s could not be imported: %w", session.GetId(), err)
			}
			out.Ids = append(out.Ids, session.GetId())
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.changed(out.GetIds()...)
	return out, nil
}

// Readies the sessions of an import: each of the profile the import was asked for when it names none, and given an id of its own when it has none or a session
// of another profile holds its id, one taken by no stored session and no other of the import, so an import never meets the sessions of
// another profile. What the others of the import continue, branch from or were delegated by follows a session given a new id
func mint(ctx context.Context, tx *sql.Tx, transcripts []*sessionsv1.Transcript, asked string) error {
	taken := map[string]bool{}
	for _, t := range transcripts {
		if t.GetSession() == nil {
			return errors.New("Nothing was imported because a transcript in the import has no session.")
		}
		taken[t.GetSession().GetId()] = true
	}
	renamed := map[string]string{}
	for _, t := range transcripts {
		session := t.GetSession()
		session.Profile = cmp.Or(session.GetProfile(), asked)
		old := session.GetId()
		if to, ok := renamed[old]; ok {
			session.Id = to
			continue
		}
		if old != "" {
			var owner string
			err := tx.QueryRowContext(ctx, `SELECT profile FROM sessions WHERE id = ?`, old).Scan(&owner)
			if errors.Is(err, sql.ErrNoRows) || err == nil && owner == session.GetProfile() {
				continue
			}
			if err != nil {
				return err
			}
		}
		for {
			id := newID(time.Now())
			var found int
			err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, id).Scan(&found)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if errors.Is(err, sql.ErrNoRows) && !taken[id] {
				session.Id, taken[id] = id, true
				break
			}
		}
		if old != "" {
			renamed[old] = session.GetId()
		}
	}
	if len(renamed) == 0 {
		return nil
	}
	for _, t := range transcripts {
		session := t.GetSession()
		if parent, ok := renamed[session.GetParentId()]; ok {
			session.ParentId = parent
		}
		if conversation, ok := renamed[session.GetConversationId()]; ok {
			session.ConversationId = conversation
		}
	}
	return nil
}

// Stores the transcript as a session of its profile, the session it came from linked only when it is one of that profile, and its
// conversation the one of that session when it continues it
func (st *store) importSession(ctx context.Context, tx *sql.Tx, t *sessionsv1.Transcript) error {
	s := t.GetSession()
	var parent any
	relation, conversation := s.GetRelation(), s.GetId()
	if s.GetParentId() != "" {
		var held string
		if tx.QueryRowContext(ctx, `SELECT conversation_id FROM sessions WHERE id = ? AND profile = ?`, s.GetParentId(), s.GetProfile()).Scan(&held) == nil {
			parent = s.GetParentId()
			if relation == sessions.RelationContinuation {
				conversation = held
			}
		}
	}
	if parent == nil {
		relation = ""
	}
	source := cmp.Or(s.GetSource(), "import")
	started := now()
	if s.GetCreated() != nil {
		started = seconds(s.GetCreated().AsTime())
	}
	var ended, active, read any
	if s.GetEnded() != nil {
		ended = seconds(s.GetEnded().AsTime())
	}
	if s.GetUpdated() != nil {
		active = seconds(s.GetUpdated().AsTime())
	}
	if s.GetRead() != nil {
		read = seconds(s.GetRead().AsTime())
	}
	usage, peer := s.GetUsage(), s.GetPeer()
	if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, profile, source, surface, created_by, relation, conversation_id, subagent_id, transcript_path, account,
		effort, speed, route_from, user_id, session_key, chat_id, chat_type, thread_id, display_name, origin_json, model, model_config, parent_session_id,
		started_at, ended_at, end_reason, api_call_count, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens, cwd,
		git_branch, git_repo_root, billing_provider, billing_base_url, estimated_cost_usd, actual_cost_usd, cost_status, cost_source, pricing_version,
		last_activity_at, rewind_count, archived, auto_archived, pinned, hidden, yolo, last_read_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''),
		NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?, NULLIF(?, ''),
		NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, ?)`,
		s.GetId(), s.GetProfile(), source, cmp.Or(s.GetSurface(), source), st.self(), relation, conversation, s.GetSubagentId(), s.GetTranscriptPath(),
		s.GetAccount(), s.GetEffort(), s.GetSpeed(), s.GetRouteFrom(), peer.GetUserId(), peer.GetSessionKey(), peer.GetChatId(),
		peer.GetChatType(), peer.GetThreadId(), peer.GetDisplayName(), peer.GetOrigin(), s.GetModel(), s.GetModelConfig(), parent, started,
		ended, s.GetEndReason(), usage.GetApiCalls(), usage.GetInput(), usage.GetOutput(), usage.GetCacheRead(), usage.GetCacheWrite(), usage.GetReasoning(),
		s.GetDirectory(), s.GetGitBranch(), s.GetGitRoot(), s.GetProvider(), s.GetBaseUrl(), usage.GetEstimatedCost(), usage.GetActualCost(),
		usage.GetCostStatus(), usage.GetCostSource(), usage.GetPricingVersion(), active, s.GetRewinds(), boolInt(s.GetArchived()),
		boolInt(s.GetAutoArchived()), boolInt(s.GetPinned()), boolInt(s.GetHidden()), boolInt(s.GetYolo()), read); err != nil {
		return err
	}
	for _, m := range t.GetMessages() {
		copied := proto.Clone(m).(*sessionsv1.Message)
		copied.Id = 0
		if err := insert(ctx, tx, s.GetId(), copied); err != nil {
			return err
		}
	}
	if err := recount(ctx, tx, s.GetId()); err != nil {
		return err
	}
	if t.GetSystemPrompt() != "" {
		if err := storePrompt(ctx, tx, s.GetId(), t.GetSystemPrompt(), t.GetTools()); err != nil {
			return err
		}
	}
	if title := s.GetTitle(); title != "" {
		stored, err := st.setTitle(ctx, tx, s.GetId(), title, cmp.Or(s.GetTitleSource(), sessions.TitleUser))
		if err != nil && stored == "" {
			next, nextErr := nextTitle(ctx, tx, s.GetProfile(), title)
			if nextErr != nil {
				return nextErr
			}
			if _, err := st.setTitle(ctx, tx, s.GetId(), next, cmp.Or(s.GetTitleSource(), sessions.TitleUser)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *store) Locate(ctx context.Context, message int64) (string, *sessionsv1.Message, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return "", nil, err
	}
	defer done()
	var session string
	if err := db.QueryRowContext(ctx, `SELECT session_id FROM messages WHERE id = ?`, message).Scan(&session); errors.Is(err, sql.ErrNoRows) {
		return "", nil, sessions.ErrNotFound
	} else if err != nil {
		return "", nil, err
	}
	found, err := scanMessage(db.QueryRowContext(ctx, `SELECT `+messageColumns+` FROM messages WHERE id = ?`, message))
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, sessions.ErrNotFound
	}
	return session, found, err
}
