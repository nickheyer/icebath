package sessions

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// messageColumns lists the messages columns selected by scanMessage in scan order.
const messageColumns = `id, role, COALESCE(content, ''), COALESCE(tool_calls, ''), COALESCE(tool_call_id, ''), COALESCE(tool_name, ''), timestamp,
	COALESCE(token_count, 0), COALESCE(finish_reason, ''), COALESCE(reasoning, ''), failed, payload, active, compacted, summary, COALESCE(api_content, ''),
	COALESCE(display_kind, ''), model_only, message_uid, COALESCE(absorbed_message_uids, ''), COALESCE(platform_message_id, ''),
	COALESCE(tool_call_uids, ''), COALESCE(tool_call_uid, ''), observed, COALESCE(once_key, ''), COALESCE(admission, ''),
	COALESCE(json_extract(CASE WHEN json_valid(display_metadata) THEN display_metadata ELSE '{}' END, '$.content_refused.notice'), ''),
	COALESCE(effect_disposition, ''), COALESCE(CASE WHEN json_valid(display_metadata) THEN CASE json_type(display_metadata) WHEN 'object'
	THEN display_metadata END END, '')`

// withheldText extracts the user's original prompt text from display_metadata for pre_llm_call-withheld messages.
const withheldText = `COALESCE(CASE WHEN json_valid(display_metadata) THEN CASE json_type(display_metadata, '$.withheld_prompt') WHEN 'text'
	THEN json_extract(display_metadata, '$.withheld_prompt') END END, '')`

// roles returns the map from each message role to the name stored in the messages role column.
var roles = sync.OnceValue(func() map[sessionsv1.Role]string {
	return map[sessionsv1.Role]string{
		sessionsv1.Role_ROLE_USER:      "user",
		sessionsv1.Role_ROLE_ASSISTANT: "assistant",
		sessionsv1.Role_ROLE_TOOL:      "tool",
		sessionsv1.Role_ROLE_SYSTEM:    "system",
	}
})

func role(text string) sessionsv1.Role {
	for value, name := range roles() {
		if name == text {
			return value
		}
	}
	return sessionsv1.Role_ROLE_UNSPECIFIED
}

// storedCall matches the OpenAI-style JSON structure stored in tool_calls.
type storedCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// scanMessage scans one row matching messageColumns and computes its version from the stored owned columns.
func scanMessage(row scanner) (*sessionsv1.Message, error) {
	m := &sessionsv1.Message{}
	var roleText, calls, absorbed, callUIDs, metadata string
	var at float64
	var payload []byte
	var failed, compacted, summary, modelOnly, observed int
	var active int
	if err := row.Scan(&m.Id, &roleText, &m.Text, &calls, &m.ToolCallId, &m.ToolName, &at, &m.Tokens, &m.FinishReason, &m.Reasoning, &failed, &payload,
		&active, &compacted, &summary, &m.Sent, &m.Display, &modelOnly, &m.Uid, &absorbed, &m.PlatformId, &callUIDs, &m.ToolCallUid, &observed, &m.Once,
		&m.Admission, &m.Refused, &m.EffectDisposition, &metadata); err != nil {
		return nil, err
	}
	lift(m, metadata)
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

// trustedStamp converts a stored timestamp to protobuf when within sessions.Trusted, or returns nil.
func trustedStamp(seconds float64) *timestamppb.Timestamp {
	if !sessions.Trusted(seconds) {
		return nil
	}
	return timestampOf(fromSeconds(seconds))
}

// drawnKeys defines the display_metadata keys managed by drawn in fixed order.
var drawnKeys = []string{"data_use", "withheld_prompt", "reasoning_tokens", "unread_excerpt", "commentary", "category"}

// drawn extracts non-zero display_metadata fields (excluding content_refused) from m.
func drawn(m *sessionsv1.Message) map[string]any {
	out := map[string]any{}
	if use := m.GetDataUse(); len(use) > 0 {
		out["data_use"] = use
	}
	if typed := m.GetWithheld(); typed != "" {
		out["withheld_prompt"] = typed
	}
	if tokens := m.GetReasoningTokens(); tokens > 0 {
		out["reasoning_tokens"] = tokens
	}
	if m.GetUnreadExcerpt() {
		out["unread_excerpt"] = true
	}
	if said := m.GetCommentary(); len(said) > 0 {
		out["commentary"] = said
	}
	if kind := m.GetCategory(); kind != "" {
		out["category"] = kind
	}
	return out
}

// storeDrawn normalizes drawn fields on m to valid UTF-8 and non-negative token counts prior to storage.
func storeDrawn(m *sessionsv1.Message) {
	for i, use := range m.GetDataUse() {
		m.DataUse[i] = storedText(use)
	}
	for i, said := range m.GetCommentary() {
		m.Commentary[i] = storedText(said)
	}
	m.Withheld, m.Category, m.ReasoningTokens = storedText(m.GetWithheld()), storedText(m.GetCategory()), max(m.GetReasoningTokens(), 0)
}

// drawnChanged returns keys from drawnKeys if their JSON encoding differs between a and b.
func drawnChanged(a, b *sessionsv1.Message) []string {
	from, to := drawn(a), drawn(b)
	var out []string
	for _, key := range drawnKeys {
		x, errX := json.Marshal(from[key])
		y, errY := json.Marshal(to[key])
		if errX != nil || errY != nil || !bytes.Equal(x, y) {
			out = append(out, key)
		}
	}
	return out
}

// heldDisplay parses display_metadata JSON for row into a map (empty if NULL or invalid), also returning raw.
func heldDisplay(ctx context.Context, q querier, row int64) (held map[string]json.RawMessage, raw sql.NullString, err error) {
	if err := q.QueryRowContext(ctx, `SELECT display_metadata FROM messages WHERE id = ?`, row).Scan(&raw); err != nil {
		return nil, raw, err
	}
	if !raw.Valid || raw.String == "" || json.Unmarshal([]byte(raw.String), &held) != nil || held == nil {
		held = map[string]json.RawMessage{}
	}
	return held, raw, nil
}

// setDrawn updates keys in dst from m, deleting any keys absent from drawn(m).
func setDrawn(held map[string]json.RawMessage, m *sessionsv1.Message, keys ...string) error {
	values := drawn(m)
	for _, key := range keys {
		delete(held, key)
		value, given := values[key]
		if !given {
			continue
		}
		data, err := json.Marshal(value)
		if err != nil {
			return err
		}
		held[key] = data
	}
	return nil
}

// displayValue serializes src to JSON, returning nil when empty so SQLite stores NULL.
func displayValue(held map[string]json.RawMessage) (any, error) {
	if len(held) == 0 {
		return nil, nil
	}
	data, err := json.Marshal(held)
	if err != nil {
		return nil, err
	}
	return string(data), nil
}

// lift populates drawn fields on m from a display_metadata JSON string, ignoring malformed entries.
func lift(m *sessionsv1.Message, metadata string) {
	var held map[string]json.RawMessage
	if metadata == "" || json.Unmarshal([]byte(metadata), &held) != nil {
		return
	}
	m.DataUse, m.Commentary = heldTexts(held["data_use"]), heldTexts(held["commentary"])
	m.Withheld, m.Category = heldText(held["withheld_prompt"]), heldText(held["category"])
	m.ReasoningTokens, m.UnreadExcerpt = heldCount(held["reasoning_tokens"]), string(held["unread_excerpt"]) == "true"
}

// heldTexts extracts string elements from a JSON array, returning nil if invalid.
func heldTexts(raw json.RawMessage) []string {
	var items []any
	if len(raw) == 0 || json.Unmarshal(raw, &items) != nil {
		return nil
	}
	var out []string
	for _, item := range items {
		if text, ok := item.(string); ok {
			out = append(out, text)
		}
	}
	return out
}

// heldText extracts a string from a JSON value, returning "" if invalid.
func heldText(raw json.RawMessage) string {
	var text string
	if len(raw) == 0 || json.Unmarshal(raw, &text) != nil {
		return ""
	}
	return text
}

// heldCount parses a positive base-10 integer from a JSON value, returning 0 otherwise.
func heldCount(raw json.RawMessage) int64 {
	n, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil || n < 1 {
		return 0
	}
	return n
}

// encodeCalls serializes tool calls as normalized UTF-8 JSON without call UIDs (stored separately in tool_call_uids).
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

// decodeCalls parses stored tool_calls JSON, returning nil if empty or malformed.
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

// visible returns the SQL WHERE clause filtering messages for view.
func visible(view sessions.View) string {
	switch view {
	case sessions.Display:
		return " AND " + shownRow("messages")
	case sessions.All:
		return ""
	}
	return " AND active = 1"
}

// Messages returns messages for session id under view in a consistent snapshot.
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

// messages queries session id rows for view, ordered by display_slot for Display and id otherwise.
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

// ToolCalls counts tool invocations per tool name across Display-visible assistant messages in ids.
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

// Shown counts distinct displayable message_uids in session id using the display page index.
func (s *store) Shown(ctx context.Context, id string) (int, error) {
	var n int
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT message_uid) FROM messages WHERE session_id = ? AND `+displayable("messages"), id).Scan(&n)
	})
	return n, err
}

// TranscriptMark returns message_count, latest message id, and transcript_revision for session id.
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

// Heads returns the maximum message id for each session in ids.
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

// Around returns a window of displayable messages around message plus optional start/end bookends.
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

// around reads the anchored message window from db.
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
	// Before and After count all displayable neighbors regardless of role filter.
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
			names[i] = roles()[r]
		}
		clause, args = " AND role IN ("+marks(len(names))+")", strings2any(names)
	}
	// Bookends sample the first and last non-empty messages outside the window.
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

// Prompts returns recent user prompts for session id, substituting withheld_prompt when present.
func (s *store) Prompts(ctx context.Context, id string, limit int) ([]*sessionsv1.Prompt, error) {
	var out []*sessionsv1.Prompt
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		out = nil
		rows, err := db.QueryContext(ctx, `SELECT m.id, m.timestamp, COALESCE(m.content, ''), `+withheldText+`, length(COALESCE(m.payload, '')) > 0,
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
			var content, typed string
			if err := rows.Scan(&p.Id, &at, &content, &typed, &p.Media, &p.Through); err != nil {
				return err
			}
			if sessions.IsSummary(content) {
				continue
			}
			content = cmp.Or(typed, content)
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

// Locate returns the session ID and message row for a single message id.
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

// sessionFirst prepends session to the scan destination slice before delegating to scanMessage.
type sessionFirst struct {
	row     scanner
	session *string
}

func (s sessionFirst) Scan(dest ...any) error {
	return s.row.Scan(append([]any{s.session}, dest...)...)
}
