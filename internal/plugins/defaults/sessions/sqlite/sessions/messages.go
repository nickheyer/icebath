package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// messageColumns are the columns of the messages table that scanMessage reads, in its order. The refusal notice and the data use list are
// read from the JSON the display_metadata column keeps for a client
const messageColumns = `id, role, COALESCE(content, ''), COALESCE(tool_calls, ''), COALESCE(tool_call_id, ''), COALESCE(tool_name, ''), timestamp,
	COALESCE(token_count, 0), COALESCE(finish_reason, ''), COALESCE(reasoning, ''), failed, payload, active, compacted, summary, COALESCE(api_content, ''),
	COALESCE(display_kind, ''), model_only, message_uid, COALESCE(absorbed_message_uids, ''), COALESCE(platform_message_id, ''),
	COALESCE(tool_call_uids, ''), COALESCE(tool_call_uid, ''), observed, COALESCE(once_key, ''), COALESCE(admission, ''),
	COALESCE(json_extract(CASE WHEN json_valid(display_metadata) THEN display_metadata ELSE '{}' END, '$.content_refused.notice'), ''),
	COALESCE(effect_disposition, ''), CASE json_type(CASE WHEN json_valid(display_metadata) THEN display_metadata ELSE '{}' END, '$.data_use')
	WHEN 'array' THEN json_extract(display_metadata, '$.data_use') ELSE '' END`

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

// storedCall is the JSON shape that stores a tool call, the same shape that providers send
type storedCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// scanMessage reads a row of messageColumns. It sets the version from the stored values of the owned columns as they are, which are the
// values insert encodes, so the version equals the one insert stamped and the one rowVersion computes for the message
func scanMessage(row scanner) (*sessionsv1.Message, error) {
	m := &sessionsv1.Message{}
	var roleText, calls, absorbed, callUIDs, use string
	var at float64
	var payload []byte
	var failed, compacted, summary, modelOnly, observed int
	var active int
	if err := row.Scan(&m.Id, &roleText, &m.Text, &calls, &m.ToolCallId, &m.ToolName, &at, &m.Tokens, &m.FinishReason, &m.Reasoning, &failed, &payload,
		&active, &compacted, &summary, &m.Sent, &m.Display, &modelOnly, &m.Uid, &absorbed, &m.PlatformId, &callUIDs, &m.ToolCallUid, &observed, &m.Once,
		&m.Admission, &m.Refused, &m.EffectDisposition, &use); err != nil {
		return nil, err
	}
	m.DataUse = dataUse(use)
	m.Removed = active == 0 && compacted == 0
	m.Role, m.Time = role(roleText), trustedStamp(at)
	m.Failed, m.Compacted, m.Summary, m.ModelOnly, m.Observed = failed != 0, compacted != 0, summary != 0, modelOnly != 0, observed != 0
	m.ToolCalls, m.Absorbed = withCallUIDs(decodeCalls(calls), callUIDs), absorbedUIDs(absorbed)
	if len(payload) > 0 {
		var extra sessionsv1.Message
		if err := proto.Unmarshal(payload, &extra); err != nil {
			return nil, err
		}
		m.Carriers, m.Media, m.Shown, m.Attachments = extra.GetCarriers(), extra.GetMedia(), extra.GetShown(), extra.GetAttachments()
		m.Spent, m.Injections = extra.GetSpent(), extra.GetInjections()
	}
	m.Version = ownedColumns{content: m.Text, calls: calls, uids: callUIDs, absorbed: absorbed, payload: payload}.version(m)
	return m, nil
}

// trustedStamp returns a stored instant as a timestamp when it lies inside the trust window of sessions.Trusted, and nil otherwise, so a
// time that a damaged or hand-edited row holds never reaches a client as a date
func trustedStamp(seconds float64) *timestamppb.Timestamp {
	if !sessions.Trusted(seconds) {
		return nil
	}
	return timestampOf(fromSeconds(seconds))
}

// dataUse returns the texts of the data use list a row's display metadata keeps, in order, and nil for none (upstream lift_data_use)
func dataUse(list string) []string {
	var items []any
	if list == "" || json.Unmarshal([]byte(list), &items) != nil {
		return nil
	}
	var out []string
	for _, item := range items {
		if use, ok := item.(string); ok {
			out = append(out, use)
		}
	}
	return out
}

// encodeCalls returns the text the tool_calls column keeps for the calls: a JSON list in the shape providers send. It returns an empty text,
// which insert stores as NULL, for no calls. The uids of the calls go to the tool_call_uids column, so the word index never reads them.
// Bytes that are no UTF-8 become the replacement character first, so the text read back encodes to the same text again
func encodeCalls(calls []*sessionsv1.ToolCall) (string, error) {
	if len(calls) == 0 {
		return "", nil
	}
	stored := make([]storedCall, len(calls))
	for i, call := range calls {
		stored[i].ID, stored[i].Type = strings.ToValidUTF8(call.GetId(), "�"), "function"
		stored[i].Function.Name = strings.ToValidUTF8(call.GetName(), "�")
		stored[i].Function.Arguments = strings.ToValidUTF8(call.GetArguments(), "�")
	}
	data, err := json.Marshal(stored)
	return string(data), err
}

// decodeCalls returns the tool calls stored in a message's calls column. It returns nil when the column is empty or its text is not a list
// of tool calls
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

// visible returns the SQL condition that limits a query of the messages table, written without an alias, to the rows that the view reads.
// The display view reads one row for each message, the row that shownRow picks
func visible(view sessions.View) string {
	switch view {
	case sessions.Display:
		return " AND " + shownRow("messages")
	case sessions.All:
		return ""
	}
	return " AND active = 1"
}

// Messages reads the rows and, for the display view, their reactions over one view of the database, and reads again once when a write
// landed between the two
func (s *store) Messages(ctx context.Context, id string, view sessions.View) ([]*sessionsv1.Message, error) {
	var out []*sessionsv1.Message
	for range 2 {
		held, err := s.snapshot(ctx, func(q querier) error {
			var err error
			out, err = messages(ctx, q, id, view)
			return err
		})
		if err != nil {
			return nil, err
		}
		if held {
			break
		}
	}
	return out, nil
}

// messages reads the rows of the session that the view reads. The model view and the view of every row come in id order. The display view
// comes in the order the user reads the session, by slot and then id, with the one row for each message that shown folds the displayable
// rows into, each with its reactions
func messages(ctx context.Context, q querier, id string, view sessions.View) ([]*sessionsv1.Message, error) {
	if view == sessions.Display {
		rows, err := placedRows(ctx, q, `SELECT `+placedColumns+` FROM messages WHERE session_id = ? AND `+displayable("messages")+
			` ORDER BY COALESCE(display_slot, id), id`, id)
		if err != nil {
			return nil, err
		}
		folded := shown(rows, shownFold{})
		out := make([]*sessionsv1.Message, len(folded))
		for i, row := range folded {
			out[i] = row.Message
		}
		if err := reacted(ctx, q, out); err != nil {
			return nil, err
		}
		return out, nil
	}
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

// ToolCalls counts the tool calls in the messages that Messages reads for Display. It reads only the calls column of the assistant rows,
// through assistantCallsIndex, with one query for each group of session ids, all on one reader, which waits insightWait for another
// process's lock
func (s *store) ToolCalls(ctx context.Context, ids []string) (map[string]int64, int, error) {
	var calls map[string]int64
	err := s.readWaiting(ctx, insightWait, func(q querier) error {
		calls = map[string]int64{}
		for _, group := range chunks(ids) {
			rows, err := q.QueryContext(ctx, `SELECT tool_calls FROM messages INDEXED BY `+assistantCallsIndex+` WHERE session_id IN (`+
				marks(len(group))+`)`+visible(sessions.Display)+` AND role = 'assistant' AND tool_calls IS NOT NULL AND tool_calls <> ''`,
				strings2any(group)...)
			if err != nil {
				return err
			}
			lists, err := collect(rows)
			if err != nil {
				return err
			}
			for _, stored := range lists {
				for _, call := range decodeCalls(stored) {
					calls[call.GetName()]++
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return calls, len(ids), nil
}

// Shown counts the messages that Messages reads for Display: the uids in the session that have a row the user can be shown. Its condition
// is the one the display page index is made with, so the count reads the rows of that index only
func (s *store) Shown(ctx context.Context, id string) (int, error) {
	var n int
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT message_uid) FROM messages WHERE session_id = ? AND `+displayable("messages"), id).Scan(&n)
	})
	return n, err
}

// TranscriptMark reads three values in one read: the message count that the triggers keep for the session, the newest message id from the
// session message index by id, and the transcript revision that the triggers move on every edit
func (s *store) TranscriptMark(ctx context.Context, id string) (int64, int64, int64, error) {
	var count, last, revision int64
	found := true
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		mark, ok, err := transcriptMark(ctx, db, id)
		count, last, revision, found = mark.Count, mark.Last, mark.Revision, ok
		return err
	})
	if err != nil {
		return 0, 0, 0, err
	}
	if !found {
		return 0, 0, 0, sessions.ErrNotFound
	}
	return count, last, revision, nil
}

// Heads reads the newest message id for each session with one step down the session message index by id. It runs one query for each group
// of session ids
func (s *store) Heads(ctx context.Context, ids []string) (map[string]int64, error) {
	var heads map[string]int64
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		heads = map[string]int64{}
		for _, group := range chunks(ids) {
			rows, err := db.QueryContext(ctx, `WITH asked(id) AS (VALUES `+strings.TrimSuffix(strings.Repeat("(?), ", len(group)), ", ")+`)
				SELECT asked.id, (SELECT MAX(m.id) FROM messages m WHERE m.session_id = asked.id) FROM asked`, strings2any(group)...)
			if err != nil {
				return err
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
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return heads, nil
}

// Around returns the messages that the user sees around the given message, in the order the user reads them: by slot, one row for each
// message by the shown-row rule. A search leaves out rewound messages and messages that only the model saw, and Around leaves them out too.
// The window has the given message at its place only when the user can be shown that row, and the user never sees a summary that only the
// model reads. Around returns an empty window when the message is not in the session. Its statements read one view of the database, read
// again once when a write landed between them
func (s *store) Around(ctx context.Context, id string, message int64, window, bookend int, keep []sessionsv1.Role) (sessions.Window, error) {
	var out sessions.Window
	for range 2 {
		held, err := s.snapshot(ctx, func(q querier) error {
			var err error
			out, err = around(ctx, q, id, message, window, bookend, keep)
			return err
		})
		if err != nil {
			return sessions.Window{}, err
		}
		if held {
			break
		}
	}
	return out, nil
}

// around reads the window of Around through q
func around(ctx context.Context, db querier, id string, message int64, window, bookend int, keep []sessionsv1.Role) (sessions.Window, error) {
	onScreen := visible(sessions.Display)
	var place int64
	var seen bool
	err := db.QueryRowContext(ctx, `SELECT COALESCE(display_slot, id), `+displayable("messages")+` FROM messages WHERE id = ? AND session_id = ?`, message,
		id).Scan(&place, &seen)
	if errors.Is(err, sql.ErrNoRows) {
		return sessions.Window{}, nil
	}
	if err != nil {
		return sessions.Window{}, err
	}
	window = max(window, 0)
	before, err := query(ctx, db, `SELECT `+messageColumns+` FROM messages WHERE session_id = ? AND COALESCE(display_slot, id) < ?`+onScreen+
		` ORDER BY COALESCE(display_slot, id) DESC, id DESC LIMIT ?`, id, place, window)
	if err != nil {
		return sessions.Window{}, err
	}
	after, err := query(ctx, db, `SELECT `+messageColumns+` FROM messages WHERE session_id = ? AND COALESCE(display_slot, id) > ?`+onScreen+
		` ORDER BY COALESCE(display_slot, id), id LIMIT ?`, id, place, window)
	if err != nil {
		return sessions.Window{}, err
	}
	// The window holds as many messages before the one given as after it, the one given counted apart when a user sees it
	out := sessions.Window{Before: len(before), After: len(after)}
	reverse(before)
	all := before
	if seen {
		at, err := query(ctx, db, `SELECT `+messageColumns+` FROM messages WHERE id = ?`, message)
		if err != nil {
			return sessions.Window{}, err
		}
		all = append(all, at...)
	}
	all = append(all, after...)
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
	// The bookends lie outside the places the window covers, at the start and the end of the session
	placeOf := `(SELECT COALESCE(edge.display_slot, edge.id) FROM messages edge WHERE edge.id = ?)`
	if out.Start, err = query(ctx, db, `SELECT `+messageColumns+` FROM messages WHERE session_id = ? AND COALESCE(display_slot, id) < `+placeOf+clause+onScreen+
		` AND length(content) > 0 ORDER BY COALESCE(display_slot, id), id LIMIT ?`, append(append([]any{id, all[0].GetId()}, args...),
		bookend)...); err != nil {
		return out, err
	}
	if out.End, err = query(ctx, db, `SELECT `+messageColumns+` FROM messages WHERE session_id = ? AND COALESCE(display_slot, id) > `+placeOf+clause+onScreen+
		` AND length(content) > 0 ORDER BY COALESCE(display_slot, id) DESC, id DESC LIMIT ?`, append(append([]any{id, all[len(all)-1].GetId()}, args...),
		bookend)...); err != nil {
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
	var out []*sessionsv1.Prompt
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		out = nil
		rows, err := db.QueryContext(ctx, `SELECT m.id, m.timestamp, COALESCE(m.content, ''), length(COALESCE(m.payload, '')) > 0,
			COALESCE((SELECT MAX(p.id) FROM messages p WHERE p.session_id = m.session_id AND p.active = 1 AND p.id < m.id), 0)
			FROM messages m WHERE m.session_id = ? AND m.role = 'user' AND m.active = 1 AND m.summary = 0
			AND (m.display_kind IS NULL OR m.display_kind = '' OR m.display_kind = 'steer') ORDER BY m.id DESC LIMIT ?`, id, limit*2+5)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() && len(out) < limit {
			var p sessionsv1.Prompt
			var at float64
			var content string
			if err := rows.Scan(&p.Id, &at, &content, &p.Media, &p.Through); err != nil {
				return err
			}
			if sessions.IsSummary(content) {
				continue
			}
			p.Text = content
			if described, ok := sessions.DescribeSkill(content, " "); ok && described != "" {
				content = described
			}
			p.Preview = strs.Line(content)
			p.Time = trustedStamp(at)
			out = append(out, &p)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Locate reads the session and the row of the message in one statement
func (s *store) Locate(ctx context.Context, message int64) (string, *sessionsv1.Message, error) {
	var session string
	var found *sessionsv1.Message
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		var err error
		found, err = scanMessage(sessionFirst{row: db.QueryRowContext(ctx, `SELECT session_id, `+messageColumns+` FROM messages WHERE id = ?`,
			message), session: &session})
		if errors.Is(err, sql.ErrNoRows) {
			found = nil
			return nil
		}
		return err
	})
	if err != nil {
		return "", nil, err
	}
	if found == nil {
		return "", nil, sessions.ErrNotFound
	}
	return session, found, nil
}

// sessionFirst reads the session id of a row that selects session_id before messageColumns, and hands the message columns to scanMessage
type sessionFirst struct {
	row     scanner
	session *string
}

func (s sessionFirst) Scan(dest ...any) error {
	return s.row.Scan(append([]any{s.session}, dest...)...)
}
