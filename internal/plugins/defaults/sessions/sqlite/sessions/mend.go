package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// In-place message repair for transcript appends (AppendBatch and worker transcript.append).
// Messages referencing an existing row by ID, or by UID plus version, update or adopt that row
// instead of inserting a duplicate. display_slot is immutable after insert.

// lentPart identifies which fields from a stored row are returned to the caller as canonical data.
type lentPart int

const (
	// lentNone indicates no canonical data needs to be returned.
	lentNone lentPart = iota
	// lentRow returns the entire stored row after a version conflict.
	lentRow
	// lentText returns only stored content after an unversioned assistant message finds existing text.
	lentText
	// lentDisplay returns display metadata fields (display, refused, drawn) missing from the incoming message.
	lentDisplay
)

// rowOutcome describes the result of repairing or adopting a single message during append.
type rowOutcome struct {
	sessions.Outcome
	part         lentPart
	wrote, calls bool
}

// mendRow resolves an incoming message against an existing row in session id, returning false if no target exists.
// Versioned messages update in place if versions match or adopt the stored row on conflict; unversioned
// assistant messages fill blank stored content or adopt existing text; Restored messages with matching content are skipped.
func mendRow(ctx context.Context, q querier, id string, m *sessionsv1.Message) (rowOutcome, bool, error) {
	var row *sessionsv1.Message
	var err error
	switch {
	case m.GetId() != 0:
		row, err = addressedRow(ctx, q, id, m.GetId(), m.GetRole())
	case m.GetUid() != "" && m.GetVersion() != "":
		row, err = currentRow(ctx, q, id, m.GetRole(), m.GetUid())
	case m.GetRestored() && m.GetUid() != "":
		return replayedRow(ctx, q, id, m)
	}
	if err != nil || row == nil {
		return rowOutcome{}, false, err
	}
	keepCallUIDs(row.GetToolCalls(), m.GetToolCalls())
	out := rowOutcome{Outcome: sessions.Outcome{Disposition: sessions.BatchRepaired}}
	final := row
	switch {
	case m.GetVersion() != "":
		if m.GetVersion() != row.GetVersion() {
			out.Disposition, out.Canonical, out.part = sessions.BatchAdopted, row, lentRow
			break
		}
		stampCalls(m)
		if final, err = rewriteRow(ctx, q, id, row, m); err != nil {
			return rowOutcome{}, false, err
		}
		out.wrote = final != row
		out.calls = out.wrote && len(final.GetToolCalls()) != len(row.GetToolCalls())
		if lent := displayLent(m, final); lent != nil {
			out.Canonical, out.part = lent, lentDisplay
		}
	case m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && blankText(row.GetText()):
		if final, err = fillBlank(ctx, q, id, row, m); err != nil {
			return rowOutcome{}, false, err
		}
		out.wrote = final != row
	case m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT:
		out.Disposition, out.Canonical, out.part = sessions.BatchAdopted, &sessionsv1.Message{Text: row.GetText()}, lentText
	}
	takeRowIdentity(m, final)
	out.ID, out.Version = final.GetId(), final.GetVersion()
	return out, true, nil
}

// addressedRow finds the target row for message in session id, falling back to an identical active
// compaction copy if the original row was folded. Returns nil if absent or of a different role.
func addressedRow(ctx context.Context, q querier, id string, message int64, r sessionsv1.Role) (*sessionsv1.Message, error) {
	var active int
	err := q.QueryRowContext(ctx, `SELECT active FROM messages WHERE id = ? AND session_id = ? AND role = ?`, message, id, roles()[r]).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if active != 0 {
		return one(ctx, q, message)
	}
	rows, err := q.QueryContext(ctx, `SELECT c.id FROM messages o JOIN messages c ON c.session_id = o.session_id AND c.message_uid = o.message_uid
		AND c.role = o.role AND c.id <> o.id AND c.active = 1
		WHERE o.id = ? AND c.content IS o.content AND c.tool_calls IS o.tool_calls AND c.tool_call_id IS o.tool_call_id
		AND c.tool_name IS o.tool_name AND c.effect_disposition IS o.effect_disposition AND c.token_count IS o.token_count
		AND c.finish_reason IS o.finish_reason AND c.reasoning IS o.reasoning AND c.failed IS o.failed AND c.payload IS o.payload
		AND c.summary IS o.summary AND c.api_content IS o.api_content AND c.display_kind IS o.display_kind
		AND c.absorbed_message_uids IS o.absorbed_message_uids AND c.tool_call_uids IS o.tool_call_uids
		AND c.platform_message_id IS o.platform_message_id AND c.observed IS o.observed AND c.admission IS o.admission
		AND c.once_key IS o.once_key ORDER BY c.id DESC`, message)
	if err != nil {
		return nil, err
	}
	copies, err := collectIDs(rows)
	if err != nil {
		return nil, err
	}
	original, err := one(ctx, q, message)
	if err != nil || len(copies) == 0 {
		return original, err
	}
	// Compare decoded display metadata fields because compaction inserts values in canonical stored form.
	var alike *sessionsv1.Message
	for _, copied := range copies {
		row, err := one(ctx, q, copied)
		if err != nil {
			return nil, err
		}
		if row.GetRefused() != original.GetRefused() || len(drawnChanged(row, original)) > 0 {
			continue
		}
		if alike != nil {
			return original, nil
		}
		alike = row
	}
	if alike == nil {
		return original, nil
	}
	return alike, nil
}

// currentRow returns the newest active row in session id matching role r and uid, or nil if none exists.
func currentRow(ctx context.Context, q querier, id string, r sessionsv1.Role, uid string) (*sessionsv1.Message, error) {
	rows, err := query(ctx, q, `SELECT `+messageColumns+` FROM messages WHERE session_id = ? AND active = 1 AND role = ? AND message_uid = ?
		ORDER BY id DESC LIMIT 1`, id, roles()[r], uid)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

// replayedRow matches a Restored message without ID or Version against active rows sharing its role and UID.
// Matching rows adopt the newest row's identity without re-inserting; modified messages are inserted as new.
func replayedRow(ctx context.Context, q querier, id string, m *sessionsv1.Message) (rowOutcome, bool, error) {
	rows, err := query(ctx, q, `SELECT `+messageColumns+` FROM messages WHERE session_id = ? AND active = 1 AND role = ? AND message_uid = ?
		ORDER BY id DESC`, id, roles()[m.GetRole()], m.GetUid())
	if err != nil {
		return rowOutcome{}, false, err
	}
	if !slices.ContainsFunc(rows, func(row *sessionsv1.Message) bool { return sameAsStored(m, row) }) {
		return rowOutcome{}, false, nil
	}
	newest := rows[0]
	takeRowIdentity(m, newest)
	return rowOutcome{Outcome: sessions.Outcome{ID: newest.GetId(), Disposition: sessions.BatchRepaired, Version: newest.GetVersion()}}, true, nil
}

// sameAsStored reports whether m matches row on owned columns and sent text, treating omitted
// tokens, summary, absorbed UIDs, tool call UIDs, and non-assistant reasoning as matching row.
func sameAsStored(m, row *sessionsv1.Message) bool {
	probe := proto.CloneOf(m)
	if probe.GetTokens() == 0 {
		probe.Tokens = row.GetTokens()
	}
	if probe.GetRole() != sessionsv1.Role_ROLE_ASSISTANT {
		probe.Reasoning = row.GetReasoning()
	}
	if !probe.GetSummary() {
		probe.Summary = row.GetSummary()
	}
	if len(probe.GetAbsorbed()) == 0 {
		probe.Absorbed = row.GetAbsorbed()
	}
	uids := false
	for _, call := range probe.GetToolCalls() {
		uids = uids || call.GetUid() != ""
	}
	if !uids {
		for i, call := range probe.GetToolCalls() {
			if call != nil && i < len(row.GetToolCalls()) {
				call.Uid = row.GetToolCalls()[i].GetUid()
			}
		}
	}
	if storedText(probe.GetText()) == loadedText(row) {
		probe.Text = row.GetText()
	}
	return rowVersion(probe) == row.GetVersion() && probe.GetSent() == row.GetSent()
}

// rewriteRow updates owned columns and commentary on row from m when any value differs,
// preserving existing non-zero token counts and display fields unrelated to text changes.
func rewriteRow(ctx context.Context, q querier, id string, row, m *sessionsv1.Message) (*sessionsv1.Message, error) {
	probe := proto.CloneOf(m)
	if probe.GetTokens() == 0 {
		probe.Tokens = row.GetTokens()
	}
	if probe.GetRole() != sessionsv1.Role_ROLE_ASSISTANT {
		probe.Reasoning, probe.Commentary = "", nil
	}
	probe.ToolCallId, probe.ToolName = storedText(probe.GetToolCallId()), storedText(probe.GetToolName())
	probe.FinishReason, probe.Reasoning = storedText(probe.GetFinishReason()), storedText(probe.GetReasoning())
	probe.EffectDisposition = storedText(probe.GetEffectDisposition())
	storeDrawn(probe)
	o, err := encodeOwned(probe)
	if err != nil {
		return nil, err
	}
	if o.version(probe) == row.GetVersion() && !slices.Contains(drawnChanged(row, probe), "commentary") {
		return row, nil
	}
	metadata, err := repairedDisplay(ctx, q, row, probe, o.content != row.GetText())
	if err != nil {
		return nil, err
	}
	if _, err := q.ExecContext(ctx, `UPDATE messages SET content = ?, tool_calls = NULLIF(?, ''), tool_call_id = NULLIF(?, ''), tool_name = NULLIF(?, ''),
		effect_disposition = NULLIF(?, ''), token_count = NULLIF(?, 0), finish_reason = NULLIF(?, ''), reasoning = NULLIF(?, ''), failed = ?,
		payload = ?, summary = ?, absorbed_message_uids = NULLIF(?, ''), tool_call_uids = NULLIF(?, ''), observed = ?, display_metadata = ?
		WHERE id = ? AND session_id = ?`, o.content, o.calls, probe.GetToolCallId(), probe.GetToolName(), probe.GetEffectDisposition(),
		probe.GetTokens(), probe.GetFinishReason(), probe.GetReasoning(), boolInt(probe.GetFailed()), o.payload, boolInt(probe.GetSummary()),
		o.absorbed, o.uids, boolInt(probe.GetObserved()), metadata, row.GetId(), id); err != nil {
		return nil, err
	}
	return one(ctx, q, row.GetId())
}

// repairedDisplay returns updated display_metadata JSON for rewriteRow, updating commentary
// and clearing typed_ask / syncing withheld_prompt when content changes.
func repairedDisplay(ctx context.Context, q querier, row, m *sessionsv1.Message, retexted bool) (any, error) {
	held, raw, err := heldDisplay(ctx, q, row.GetId())
	if err != nil {
		return nil, err
	}
	before, err := displayValue(held)
	if err != nil {
		return nil, err
	}
	keys := []string{"commentary"}
	if retexted {
		delete(held, "typed_ask")
		keys = append(keys, "withheld_prompt")
	}
	if err := setDrawn(held, m, keys...); err != nil {
		return nil, err
	}
	after, err := displayValue(held)
	if err != nil || after == before {
		if raw.Valid {
			return raw.String, err
		}
		return nil, err
	}
	return after, nil
}

// fillBlank updates blank assistant content in place using an optimistic compare on existing content.
func fillBlank(ctx context.Context, q querier, id string, row, m *sessionsv1.Message) (*sessionsv1.Message, error) {
	text := storedText(m.GetText())
	if text == row.GetText() {
		return row, nil
	}
	result, err := q.ExecContext(ctx, `UPDATE messages SET content = ? WHERE id = ? AND session_id = ? AND COALESCE(content, '') = ?`, text,
		row.GetId(), id, row.GetText())
	if err != nil {
		return nil, err
	}
	if changed, err := result.RowsAffected(); err != nil || changed == 0 {
		return row, err
	}
	return one(ctx, q, row.GetId())
}

// displayLent returns stored display fields (display, refused, and drawn fields) absent from m, or nil if none.
func displayLent(m, row *sessionsv1.Message) *sessionsv1.Message {
	lent := &sessionsv1.Message{}
	if m.GetDisplay() == "" {
		lent.Display = row.GetDisplay()
	}
	if m.GetRefused() == "" {
		lent.Refused = row.GetRefused()
	}
	if len(m.GetDataUse()) == 0 {
		lent.DataUse = row.GetDataUse()
	}
	if m.GetWithheld() == "" {
		lent.Withheld = row.GetWithheld()
	}
	if m.GetReasoningTokens() <= 0 {
		lent.ReasoningTokens = row.GetReasoningTokens()
	}
	if !m.GetUnreadExcerpt() {
		lent.UnreadExcerpt = row.GetUnreadExcerpt()
	}
	if len(m.GetCommentary()) == 0 {
		lent.Commentary = row.GetCommentary()
	}
	if m.GetCategory() == "" {
		lent.Category = row.GetCategory()
	}
	if lent.Display == "" && lent.Refused == "" && len(drawn(lent)) == 0 {
		return nil
	}
	return lent
}

// takeRowIdentity copies authoritative row state (ID, time, version, and identity) from row onto m.
func takeRowIdentity(m, row *sessionsv1.Message) {
	m.Id, m.Time, m.Version = row.GetId(), row.GetTime(), row.GetVersion()
	restoreRowIdentity(m, row)
}

// lendRows serializes canonical row outcomes onto worker annotations in message order.
func lendRows(notes []workers.Annotation, done []rowOutcome) error {
	for i, o := range done {
		if i >= len(notes) {
			break
		}
		lent, err := lentObject(o)
		if err != nil {
			return err
		}
		notes[i].Canonical = lent
	}
	return nil
}

// lentObject encodes the canonical fields of o as JSON for the worker wire protocol, or nil if none.
func lentObject(o rowOutcome) (json.RawMessage, error) {
	switch o.part {
	case lentRow:
		return protojson.MarshalOptions{UseProtoNames: true}.Marshal(o.Canonical)
	case lentText:
		return json.Marshal(map[string]any{"text": o.Canonical.GetText(), "_content_only": true})
	case lentDisplay:
		lent := map[string]any{"_metadata_only": true}
		if display := o.Canonical.GetDisplay(); display != "" {
			lent["display"] = display
		}
		if notice := o.Canonical.GetRefused(); notice != "" {
			lent["refused"] = notice
		}
		if use := o.Canonical.GetDataUse(); len(use) > 0 {
			lent["data_use"] = use
		}
		if typed := o.Canonical.GetWithheld(); typed != "" {
			lent["withheld"] = typed
		}
		if tokens := o.Canonical.GetReasoningTokens(); tokens > 0 {
			lent["reasoning_tokens"] = tokens
		}
		if o.Canonical.GetUnreadExcerpt() {
			lent["unread_excerpt"] = true
		}
		if said := o.Canonical.GetCommentary(); len(said) > 0 {
			lent["commentary"] = said
		}
		if kind := o.Canonical.GetCategory(); kind != "" {
			lent["category"] = kind
		}
		return json.Marshal(lent)
	}
	return nil, nil
}
