package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The repair of a message that names a stored row, which a worker's transcript append and AppendBatch run in their write before they store
// the message (upstream transcript_repair.py). A message names a row by its Id, or by its Uid with the Version a read of the row gave it,
// and is then never stored again: the row takes what the message changed when the row is still what the message last read, a blank reply
// takes the message's text, and a row another writer changed is lent back to the caller as it is stored. A message marked Restored that
// replays an active row of its uid as stored names that row too. The display slot of a row is written by its insert and never updated, so a
// repair in place leaves every row at its place

// lentPart names the part of a stored row that an append lends to the message that named the row, for the caller to take in place of
// what it sent
type lentPart int

const (
	// Nothing is lent
	lentNone lentPart = iota
	// The whole row as stored: another writer changed the row the message named with its version
	lentRow
	// The stored text alone: a message without a version named a reply that another writer had filled
	lentText
	// The display kind, the refusal notice and the data use that the row holds and the message lacked
	lentDisplay
)

// rowOutcome is what an append did with one message: the outcome a batch append returns, with the stored row it lent in Canonical, the
// part of the row that is, whether the append changed a stored row in place, and whether that change changed the number of tool calls
type rowOutcome struct {
	sessions.Outcome
	part         lentPart
	wrote, calls bool
}

// mendRow resolves a message of an append that names a stored row of the session and repairs or adopts that row inside the caller's write.
// It reports false when the message names no row the session holds, and insert then stores it as new. A message with an Id names the row
// that addressedRow finds, and one with a Uid and a Version the newest active row of its role with that uid. Then:
//
//   - With a version that the row no longer has, another writer changed the row after the message was read: nothing is written and the
//     row as stored is lent whole (BatchAdopted).
//   - With the row's version, the message is the newer state of the row: the columns the message owns are written over the row when one of
//     them differs, a token count of 0 keeping the stored one, and the display kind, refusal notice and data use the message lacks are lent
//     from the row (BatchRepaired).
//   - Without a version, a reply whose stored text is blank takes the message's text, compared with the text it holds in the same
//     statement, so a stream cut off before its text was stored is filled in (BatchRepaired). A reply with stored text was filled by
//     another writer, and its text alone is lent (BatchAdopted). A row of another role is left as it is (BatchRepaired).
//
// Before the row is written, each call of the message that lost its uid takes the uid the row holds for the same call (keepCallUIDs), and a
// call the message added gets a new one. Last the message takes the row state of the row as stored (takeRowIdentity). A message without an
// Id or a Version but marked Restored, with a uid, is replayedRow's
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

// addressedRow returns the stored row a message names by its id: the row with that id in the session while it is active, else the one
// active copy of it that a compaction made, with the uid, the role, every column the message owns and the text sent, display kind,
// platform id, refusal notice, data use, admission and once key of the row alike, else the row itself. A time is no identity here, since a
// copy takes the time it was stored at, and of the display metadata a copy keeps only the refusal notice and the data use, so those are the
// parts compared. It returns nil for an id the session does not hold and for a row of another role
func addressedRow(ctx context.Context, q querier, id string, message int64, r sessionsv1.Role) (*sessionsv1.Message, error) {
	var active int
	err := q.QueryRowContext(ctx, `SELECT active FROM messages WHERE id = ? AND session_id = ? AND role = ?`, message, id, roles[r]).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	target := message
	if active == 0 {
		rows, err := q.QueryContext(ctx, `SELECT c.id FROM messages o JOIN messages c ON c.session_id = o.session_id AND c.message_uid = o.message_uid
			AND c.role = o.role AND c.id <> o.id AND c.active = 1
			WHERE o.id = ? AND c.content IS o.content AND c.tool_calls IS o.tool_calls AND c.tool_call_id IS o.tool_call_id
			AND c.tool_name IS o.tool_name AND c.effect_disposition IS o.effect_disposition AND c.token_count IS o.token_count
			AND c.finish_reason IS o.finish_reason AND c.reasoning IS o.reasoning AND c.failed IS o.failed AND c.payload IS o.payload
			AND c.summary IS o.summary AND c.api_content IS o.api_content AND c.display_kind IS o.display_kind
			AND c.absorbed_message_uids IS o.absorbed_message_uids AND c.tool_call_uids IS o.tool_call_uids
			AND c.platform_message_id IS o.platform_message_id AND c.observed IS o.observed AND c.admission IS o.admission
			AND c.once_key IS o.once_key AND json_extract(CASE WHEN json_valid(c.display_metadata) THEN c.display_metadata ELSE '{}' END, '$.content_refused.notice')
				IS json_extract(CASE WHEN json_valid(o.display_metadata) THEN o.display_metadata ELSE '{}' END, '$.content_refused.notice')
			AND json_extract(CASE WHEN json_valid(c.display_metadata) THEN c.display_metadata ELSE '{}' END, '$.data_use')
				IS json_extract(CASE WHEN json_valid(o.display_metadata) THEN o.display_metadata ELSE '{}' END, '$.data_use')
			ORDER BY c.id DESC LIMIT 2`, message)
		if err != nil {
			return nil, err
		}
		copies, err := collectIDs(rows)
		if err != nil {
			return nil, err
		}
		if len(copies) == 1 {
			target = copies[0]
		}
	}
	return one(ctx, q, target)
}

// currentRow returns the newest active row of the session with the role and the uid, the row that holds the message now, and nil when no
// active row holds it. A message that only resembles a stored one carries no version, so it never comes here
func currentRow(ctx context.Context, q querier, id string, r sessionsv1.Role, uid string) (*sessionsv1.Message, error) {
	rows, err := query(ctx, q, `SELECT `+messageColumns+` FROM messages WHERE session_id = ? AND active = 1 AND role = ? AND message_uid = ?
		ORDER BY id DESC LIMIT 1`, id, roles[r], uid)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

// replayedRow reports whether a message marked Restored, without an Id or a Version, is a stored message handed to the append again: one of
// the active rows of the session with its role and uid replays as the message does (sameAsStored). Such a message is not stored again and
// takes the row state of the newest of those rows (BatchRepaired). A restored message that differs from each of them was edited since it
// was read, and is stored as new
func replayedRow(ctx context.Context, q querier, id string, m *sessionsv1.Message) (rowOutcome, bool, error) {
	rows, err := query(ctx, q, `SELECT `+messageColumns+` FROM messages WHERE session_id = ? AND active = 1 AND role = ? AND message_uid = ?
		ORDER BY id DESC`, id, roles[m.GetRole()], m.GetUid())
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

// sameAsStored reports whether the message replays as the stored row: the columns the message owns and the text sent to the model are the
// row's. A token count of 0, an unset summary flag, no absorbed uids and calls without uids stand for the row's, because a message rebuilt
// from the store may leave them out. The reasoning of a message of a role other than assistant stands for the row's too, because insert
// keeps reasoning on an assistant message alone, so storing the message again would store none. Its text matches when it is the row's text
// as a load of the transcript hands it out (loadedText), and the message's own text is never trimmed, so text that differs from that is an
// edit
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

// rewriteRow writes the columns the message owns over the stored row when one of them differs, a token count of 0 keeping the stored one,
// and returns the row as stored after the write, or the row itself when nothing differs. The columns are encoded as insert encodes them, so
// the version of the row read back is the version of the message: reasoning is kept on an assistant message alone, as insert keeps it on a
// copy, and the call id, tool name, effect disposition, finish reason and reasoning are written as UTF-8, the form a TEXT column keeps, with
// each byte that is no UTF-8 made the replacement character the way the text is (upstream _serialized_message_row). A typed ask kept in the
// display metadata names the text it was taken from, so a new text removes it, while every other key of the display metadata, the display
// kind, the text sent, the platform id, the uids, the time, the state and the display slot of the row stay
func rewriteRow(ctx context.Context, q querier, id string, row, m *sessionsv1.Message) (*sessionsv1.Message, error) {
	probe := proto.CloneOf(m)
	if probe.GetTokens() == 0 {
		probe.Tokens = row.GetTokens()
	}
	if probe.GetRole() != sessionsv1.Role_ROLE_ASSISTANT {
		probe.Reasoning = ""
	}
	probe.ToolCallId, probe.ToolName = storedText(probe.GetToolCallId()), storedText(probe.GetToolName())
	probe.FinishReason, probe.Reasoning = storedText(probe.GetFinishReason()), storedText(probe.GetReasoning())
	probe.EffectDisposition = storedText(probe.GetEffectDisposition())
	o, err := encodeOwned(probe)
	if err != nil {
		return nil, err
	}
	if o.version(probe) == row.GetVersion() {
		return row, nil
	}
	if _, err := q.ExecContext(ctx, `UPDATE messages SET content = ?, tool_calls = NULLIF(?, ''), tool_call_id = NULLIF(?, ''), tool_name = NULLIF(?, ''),
		effect_disposition = NULLIF(?, ''), token_count = NULLIF(?, 0), finish_reason = NULLIF(?, ''), reasoning = NULLIF(?, ''), failed = ?,
		payload = ?, summary = ?, absorbed_message_uids = NULLIF(?, ''), tool_call_uids = NULLIF(?, ''), observed = ?,
		display_metadata = CASE WHEN json_valid(display_metadata) AND json_extract(display_metadata, '$.typed_ask') IS NOT NULL
			AND content IS NOT ? THEN NULLIF(json_remove(display_metadata, '$.typed_ask'), '{}') ELSE display_metadata END
		WHERE id = ? AND session_id = ?`, o.content, o.calls, probe.GetToolCallId(), probe.GetToolName(), probe.GetEffectDisposition(),
		probe.GetTokens(), probe.GetFinishReason(), probe.GetReasoning(), boolInt(probe.GetFailed()), o.payload, boolInt(probe.GetSummary()),
		o.absorbed, o.uids, boolInt(probe.GetObserved()), o.content, row.GetId(), id); err != nil {
		return nil, err
	}
	return one(ctx, q, row.GetId())
}

// fillBlank writes the message's text over a reply whose stored text is blank, while the row still holds that text, and returns the row as
// stored after the write, or the row itself when nothing was written. Nothing is written when the texts are already alike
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

// displayLent returns the display kind, refusal notice and data use of the stored row that the message lacks, for the caller to take, and
// nil when the row holds none of those the message lacks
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
	if lent.Display == "" && lent.Refused == "" && len(lent.DataUse) == 0 {
		return nil
	}
	return lent
}

// takeRowIdentity gives the message the row state of the stored row that holds it: the id, time and version of the row, and the identity
// the row holds (restoreRowIdentity), since the stored identity wins over the message's
func takeRowIdentity(m, row *sessionsv1.Message) {
	m.Id, m.Time, m.Version = row.GetId(), row.GetTime(), row.GetVersion()
	restoreRowIdentity(m, row)
}

// lendRows sets on the annotation of each message of a worker's append the part of the stored row the append lent to the message, the
// outcomes in the order of the messages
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

// lentObject returns the part of the stored row an append lent as the JSON object the worker wire carries, nil when it lent none: a whole
// row as the protojson object of the message with the proto field names, the stored text as {"text", "_content_only": true}, and the
// display kind, refusal notice and data use as the keys "display", "refused" and "data_use" that the row holds beside "_metadata_only": true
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
		return json.Marshal(lent)
	}
	return nil, nil
}
