package sessions

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// A prune shortens what the model reads of a few stored messages and adds, drops or moves none, so it rewrites each changed row where it is
// stored instead of folding the whole transcript after the first change and storing it again. The row keeps its id and its place for the
// model, and leaves one archived twin with its old body at its display slot. Each row is checked against the version the pruned message was
// read at, so a prune never writes over a row that another writer changed after the read

func (s *store) RewritePruned(ctx context.Context, id string, changes []sessions.PrunedChange, patch map[string]any) (int, error) {
	if len(changes) == 0 && patch == nil {
		return 0, nil
	}
	var replacements []*sessionsv1.Message
	for _, change := range changes {
		if change.Replacement != nil {
			replacements = append(replacements, change.Replacement)
		}
	}
	// A write tried again, and a write that failed, leave no uid or version of a rolled back rewrite on the replacements
	given, calls := asGiven(replacements), givenCalls(replacements)
	rewritten := 0
	err := s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		given()
		calls()
		var err error
		rewritten, err = s.rewritePrunedTx(ctx, tx, id, changes, patch)
		return err
	})
	if err != nil {
		given()
		calls()
		return 0, err
	}
	if rewritten > 0 || patch != nil {
		s.changed(id)
	}
	return rewritten, nil
}

// rewritePrunedTx rewrites the pruned rows inside the caller's write and returns how many it rewrote. The process that runs the session is
// checked first, then a session a summary ended refuses with *fault.CompressionClosed naming the tip of its compression chain, as an
// append does, and every change is named and checked before the first row is written, so a refusal leaves the transcript and the model
// settings as they were. The patch is merged into the model settings in the same write: each key takes its value and a nil value removes
// its key
func (s *store) rewritePrunedTx(ctx context.Context, tx *sql.Tx, id string, changes []sessions.PrunedChange, patch map[string]any) (int, error) {
	if err := s.check(ctx, tx, id, true); err != nil {
		return 0, err
	}
	if err := pruneOpen(ctx, tx, id); err != nil {
		return 0, err
	}
	var plans []prunePlan
	named := map[int64]bool{}
	for _, change := range changes {
		plan, err := planPrune(ctx, tx, id, change)
		if err != nil {
			return 0, err
		}
		// Two changes of one row can't both be written over the body they were read at
		if named[plan.row.GetId()] {
			return 0, fault.PruneRowUnresolved(id)
		}
		named[plan.row.GetId()] = true
		if plan.writes() {
			plans = append(plans, plan)
		}
	}
	if len(plans) > 0 {
		columns, err := twinColumns(ctx, tx)
		if err != nil {
			return 0, err
		}
		for _, plan := range plans {
			if err := rewritePrunedRow(ctx, tx, columns, plan); err != nil {
				return 0, err
			}
		}
	}
	if patch != nil {
		if err := reconfigure(ctx, tx, id, func(merged map[string]json.RawMessage) error {
			return overlayConfig(merged, patch)
		}); err != nil {
			return 0, err
		}
	}
	// No row enters or leaves the active set, so the message count stays, and the tool call count follows a prune that dropped a call
	if slices.ContainsFunc(plans, func(plan prunePlan) bool { return plan.calls }) {
		if err := recount(ctx, tx, id); err != nil {
			return 0, err
		}
	}
	return len(plans), nil
}

// pruneOpen refuses, in the transaction, a prune of a session that a summary ended with *fault.CompressionClosed naming the tip of its
// compression chain, the session that takes its writes now. A summary ended the session only when it has an end time with that reason, as
// upstream's _ended_by_compression reads it
func pruneOpen(ctx context.Context, tx *sql.Tx, id string) error {
	var reason sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT CASE WHEN ended_at IS NOT NULL THEN end_reason END FROM sessions WHERE id = ?`, id).
		Scan(&reason); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return sessions.ErrNotFound
		}
		return err
	}
	if reason.String != sessions.EndCompression {
		return nil
	}
	tip, err := tipOn(ctx, tx, id)
	if err != nil {
		return err
	}
	return &fault.CompressionClosed{Session: id, Tip: tip}
}

// givenCalls returns a function that puts back on the messages the uid of the call each answers and the uid of each of their tool calls as
// they were given, which a rewrite stamps from the row it wrote and asGiven does not keep, so a rolled back rewrite leaves none of them
func givenCalls(list []*sessionsv1.Message) func() {
	type stamps struct {
		call  string
		calls []string
	}
	kept := make([]stamps, len(list))
	for i, m := range list {
		kept[i].call = m.GetToolCallUid()
		for _, call := range m.GetToolCalls() {
			kept[i].calls = append(kept[i].calls, call.GetUid())
		}
	}
	return func() {
		for i, m := range list {
			if m == nil {
				continue
			}
			m.ToolCallUid = kept[i].call
			for j, call := range m.GetToolCalls() {
				if call != nil && j < len(kept[i].calls) {
					call.Uid = kept[i].calls[j]
				}
			}
		}
	}
}

// prunePlan is the rewrite of one stored row: the row as the write read it, the replacement that the store stamps, the columns that change
// with their new values, and whether the tool calls, the refusal notice and the data use change
type prunePlan struct {
	row, replacement    *sessionsv1.Message
	columns             []prunedColumn
	calls, refused, use bool
}

// writes reports whether the change gives the row anything new
func (p prunePlan) writes() bool {
	return len(p.columns) > 0 || p.calls || p.refused || p.use
}

// planPrune names the stored row of the change, checks it, and finds the columns where the replacement differs from the message as it was
// written before the prune, with the text and tool calls the row was named and checked by (pruneBase). A replacement with another role
// refuses with fault.ErrPruneRowUnresolved
func planPrune(ctx context.Context, tx *sql.Tx, session string, change sessions.PrunedChange) (prunePlan, error) {
	row, err := pruneTarget(ctx, tx, session, change)
	if err != nil {
		return prunePlan{}, err
	}
	replacement := change.Replacement
	if replacement == nil || replacement.GetRole() != row.GetRole() {
		return prunePlan{}, fault.PruneRowUnresolved(session)
	}
	before := pruneBase(change)
	old, oldCalls, err := prunedColumns(before)
	if err != nil {
		return prunePlan{}, err
	}
	updated, calls, err := prunedColumns(replacement)
	if err != nil {
		return prunePlan{}, err
	}
	plan := prunePlan{row: row, replacement: replacement, calls: calls != oldCalls, refused: replacement.GetRefused() != before.GetRefused(),
		use: !slices.Equal(replacement.GetDataUse(), before.GetDataUse())}
	for i, column := range updated {
		if !samePruned(old[i].value, column.value) {
			plan.columns = append(plan.columns, column)
		}
	}
	return plan, nil
}

// pruneBase returns the message the replacement of a change is compared with: Before, else Original, with the text and the tool calls of
// Original over it where Original carries them, since the row was named and checked by those, so the row ends up holding what the
// replacement gives it. The caller's messages are left as they are
func pruneBase(change sessions.PrunedChange) *sessionsv1.Message {
	base := proto.Clone(cmp.Or(change.Before, change.Original)).(*sessionsv1.Message)
	if text := change.Original.GetText(); text != "" {
		base.Text = text
	}
	if calls := change.Original.GetToolCalls(); len(calls) > 0 {
		base.ToolCalls = calls
	}
	return base
}

// pruneTarget names the active row of the session that a change rewrites, and checks that it still holds the message the prune read. The
// row is Original's Id, else the newest active row of the role with Original's uid when Original carries a version, else for a tool result
// the active tool rows answering its call id, else for a reply with tool calls the active replies whose call ids are the same in order, else
// the active rows of the role with its text. The role, text, call id, tool calls and uid are Original's where it carries them and Before's
// where it does not; the id and the version are Original's alone. A user or system message, a message the alternation repair merged, and
// a change that names no row or more than one refuse with fault.ErrPruneRowUnresolved. A named row that is gone, inactive or of another
// role, or that holds another version, or with no version another role, text, call id or tool calls, refuses with fault.ErrPruneRowStale
func pruneTarget(ctx context.Context, tx *sql.Tx, session string, change sessions.PrunedChange) (*sessionsv1.Message, error) {
	original, before := change.Original, cmp.Or(change.Before, change.Original)
	role := cmp.Or(original.GetRole(), before.GetRole())
	merged := len(original.GetAbsorbedIds()) > 0 || len(before.GetAbsorbedIds()) > 0 || original.GetMerged() > 0 || before.GetMerged() > 0
	if role != sessionsv1.Role_ROLE_ASSISTANT && role != sessionsv1.Role_ROLE_TOOL || merged {
		return nil, fault.PruneRowUnresolved(session)
	}
	text, callID, uid := cmp.Or(original.GetText(), before.GetText()), cmp.Or(original.GetToolCallId(), before.GetToolCallId()),
		cmp.Or(original.GetUid(), before.GetUid())
	calls := original.GetToolCalls()
	if len(calls) == 0 {
		calls = before.GetToolCalls()
	}
	version := original.GetVersion()
	var ids []int64
	var err error
	switch {
	case original.GetId() > 0:
		ids = []int64{original.GetId()}
	case uid != "" && version != "":
		ids, err = pruneIDs(ctx, tx, `SELECT id FROM messages WHERE session_id = ? AND active = 1 AND role = ? AND message_uid = ? ORDER BY id DESC
			LIMIT 1`, session, roles[role], uid)
		// A message read from the store whose uid no active row holds any more lost its row to another writer
		if err == nil && len(ids) == 0 {
			return nil, fault.PruneRowStale(session)
		}
	case role == sessionsv1.Role_ROLE_TOOL && callID != "":
		ids, err = pruneIDs(ctx, tx, `SELECT id FROM messages WHERE session_id = ? AND active = 1 AND role = 'tool' AND tool_call_id = ?`, session,
			callID)
	case role == sessionsv1.Role_ROLE_ASSISTANT && len(calls) > 0:
		ids, err = pruneCallRows(ctx, tx, session, calls)
	default:
		ids, err = pruneTextRows(ctx, tx, session, role, text)
	}
	if err != nil {
		return nil, err
	}
	if len(ids) != 1 {
		return nil, fault.PruneRowUnresolved(session)
	}
	row, err := scanMessage(tx.QueryRowContext(ctx, `SELECT `+messageColumns+` FROM messages WHERE id = ? AND session_id = ? AND active = 1`, ids[0],
		session))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fault.PruneRowStale(session)
	}
	if err != nil {
		return nil, err
	}
	if row.GetRole() != role {
		return nil, fault.PruneRowStale(session)
	}
	if version != "" {
		if row.GetVersion() != version {
			return nil, fault.PruneRowStale(session)
		}
		return row, nil
	}
	same, err := rowHoldsIdentity(row, role, text, callID, calls)
	if err != nil {
		return nil, err
	}
	if !same {
		return nil, fault.PruneRowStale(session)
	}
	return row, nil
}

// pruneIDs runs a query that selects message ids and reads every id
func pruneIDs(ctx context.Context, tx *sql.Tx, text string, args ...any) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, text, args...)
	if err != nil {
		return nil, err
	}
	return collectIDs(rows)
}

// pruneCallRows returns the ids of the active replies of the session whose tool calls carry the ids of the calls, in the same order
func pruneCallRows(ctx context.Context, tx *sql.Tx, session string, calls []*sessionsv1.ToolCall) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, tool_calls FROM messages WHERE session_id = ? AND active = 1 AND role = 'assistant'
		AND tool_calls IS NOT NULL`, session)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	wanted := pruneCallIDs(calls)
	var out []int64
	for rows.Next() {
		var row int64
		var stored string
		if err := rows.Scan(&row, &stored); err != nil {
			return nil, err
		}
		if slices.Equal(pruneCallIDs(decodeCalls(stored)), wanted) {
			out = append(out, row)
		}
	}
	return out, rows.Err()
}

// pruneTextRows returns the ids of the active rows of the session with the role whose text reads as the given text when a load of the
// transcript compares both (loadedText): a user or assistant text without recalled memory a model echoed into it and without the spaces
// around it, any other text whole as insert stores it (upstream _matching_active_ids, which reads the held text through
// _loaded_view_content)
func pruneTextRows(ctx context.Context, tx *sql.Tx, session string, role sessionsv1.Role, text string) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, COALESCE(content, '') FROM messages WHERE session_id = ? AND active = 1 AND role = ?`, session,
		roles[role])
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	wanted := loadedText(&sessionsv1.Message{Role: role, Text: text})
	var out []int64
	for rows.Next() {
		var row int64
		var stored string
		if err := rows.Scan(&row, &stored); err != nil {
			return nil, err
		}
		if loadedText(&sessionsv1.Message{Role: role, Text: stored}) == wanted {
			out = append(out, row)
		}
	}
	return out, rows.Err()
}

// pruneCallIDs returns the id of each call as the provider gave it, in order
func pruneCallIDs(calls []*sessionsv1.ToolCall) []string {
	out := make([]string, len(calls))
	for i, call := range calls {
		out[i] = call.GetId()
	}
	return out
}

// rowHoldsIdentity reports whether the stored row has the role, the text as a load of the transcript compares it (loadedText), the call id
// and the tool calls, each compared as insert stores it
func rowHoldsIdentity(row *sessionsv1.Message, role sessionsv1.Role, text, callID string, calls []*sessionsv1.ToolCall) (bool, error) {
	if row.GetRole() != role || loadedText(row) != loadedText(&sessionsv1.Message{Role: role, Text: text}) || row.GetToolCallId() != callID {
		return false, nil
	}
	want, err := encodeCalls(calls)
	if err != nil {
		return false, err
	}
	have, err := encodeCalls(row.GetToolCalls())
	return want == have, err
}

// prunedColumn is a column a prune writes, with the value a message gives it as insert stores it
type prunedColumn struct {
	name  string
	value any
}

// prunedColumns returns the columns of a row that a prune writes from the message in a fixed order, and apart from them the text of its tool
// calls. The session, role, call id, time, state, display slot, uids, admission and once key of a row are its identity and place, which a
// prune never writes. The tool calls with their uids, and the refusal notice and the data use in the display metadata, are written on
// their own
func prunedColumns(m *sessionsv1.Message) ([]prunedColumn, string, error) {
	o, err := encodeOwned(m)
	if err != nil {
		return nil, "", err
	}
	text := func(value string) any {
		if value == "" {
			return nil
		}
		return value
	}
	var tokens any
	if m.GetTokens() != 0 {
		tokens = m.GetTokens()
	}
	return []prunedColumn{
		{"content", o.content},
		{"tool_name", text(m.GetToolName())},
		{"effect_disposition", text(m.GetEffectDisposition())},
		{"token_count", tokens},
		{"finish_reason", text(m.GetFinishReason())},
		{"reasoning", text(m.GetReasoning())},
		{"failed", boolInt(m.GetFailed())},
		{"payload", o.payload},
		{"summary", boolInt(m.GetSummary())},
		{"api_content", text(m.GetSent())},
		{"display_kind", text(m.GetDisplay())},
		{"absorbed_message_uids", text(o.absorbed)},
		{"platform_message_id", text(m.GetPlatformId())},
		{"observed", boolInt(m.GetObserved())},
	}, o.calls, nil
}

// samePruned reports whether two values of one column are stored alike
func samePruned(a, b any) bool {
	if x, ok := a.([]byte); ok {
		y, ok := b.([]byte)
		return ok && bytes.Equal(x, y)
	}
	return a == b
}

// twinColumns returns the quoted names of the columns of messages that a twin copies from its row as they are: every column but the id, the
// state and the display slot, which the twin sets itself
func twinColumns(ctx context.Context, tx *sql.Tx) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT name FROM pragma_table_info('messages') WHERE name NOT IN ('id', 'active', 'compacted', 'display_slot')
		ORDER BY cid`)
	if err != nil {
		return nil, err
	}
	names, err := collect(rows)
	if err != nil {
		return nil, err
	}
	for i, name := range names {
		names[i] = sqlitex.Quote(name)
	}
	return names, nil
}

// rewritePrunedRow rewrites one row in place inside the caller's write. First the twin copies every column of the row, its model-only flag
// included, archived and at the row's display slot, so the twin of a row a person was shown is the row shown for its message from now on,
// and the twin of a row only the model read stays hidden. Then the row takes the changed columns and becomes model-only: it keeps its id and
// its place for the model. A replacement whose tool calls change keeps the uid the row holds for each call it still makes, and a call it
// adds gets a new uid. Last the replacement takes the version of the row as stored and the identity the row holds (restoreRowIdentity),
// since the stored identity wins over the message's
func rewritePrunedRow(ctx context.Context, tx *sql.Tx, columns []string, plan prunePlan) error {
	row, replacement := plan.row.GetId(), plan.replacement
	list := strings.Join(columns, ", ")
	result, err := tx.ExecContext(ctx, `INSERT INTO messages (`+list+`, active, compacted, display_slot) SELECT `+list+`, 0, 1, COALESCE(display_slot, id)
		FROM messages WHERE id = ?`, row)
	if err != nil {
		return err
	}
	twin, err := result.LastInsertId()
	if err != nil {
		return err
	}
	// The reactions to a row a person was shown go with the twin, which a person is shown in its place
	if !plan.row.GetModelOnly() {
		if _, err := tx.ExecContext(ctx, `UPDATE message_reactions SET message_id = ? WHERE message_id = ?`, twin, row); err != nil {
			return err
		}
	}
	sets, args := make([]string, 0, len(plan.columns)+4), make([]any, 0, len(plan.columns)+4)
	for _, column := range plan.columns {
		sets, args = append(sets, column.name+" = ?"), append(args, column.value)
	}
	if plan.calls {
		keepCallUIDs(plan.row.GetToolCalls(), replacement.GetToolCalls())
		stampCalls(replacement)
		calls, err := encodeCalls(replacement.GetToolCalls())
		if err != nil {
			return err
		}
		uids, err := encodeCallUIDs(replacement.GetToolCalls())
		if err != nil {
			return err
		}
		sets, args = append(sets, `tool_calls = NULLIF(?, '')`, `tool_call_uids = NULLIF(?, '')`), append(args, calls, uids)
	}
	if plan.refused || plan.use {
		metadata, err := pruneDisplay(ctx, tx, plan)
		if err != nil {
			return err
		}
		sets, args = append(sets, "display_metadata = ?"), append(args, metadata)
	}
	sets = append(sets, "model_only = 1")
	if _, err := tx.ExecContext(ctx, `UPDATE messages SET `+strings.Join(sets, ", ")+` WHERE id = ?`, append(args, row)...); err != nil {
		return err
	}
	stored, err := one(ctx, tx, row)
	if err != nil {
		return err
	}
	replacement.Version = stored.GetVersion()
	restoreRowIdentity(replacement, stored)
	return nil
}

// keepCallUIDs gives each call of a message that rewrites a stored row, and that lost its uid, the uid the stored row holds for the same call,
// so a rewrite never writes the uid of a call away. Calls are matched by callID, occurrence by occurrence: the nth call of a provider id takes
// the uid of the nth stored call of that id. A provider id that a call of the message still carries a uid for keeps the message's uids, and
// a call the message dropped keeps none
func keepCallUIDs(stored, calls []*sessionsv1.ToolCall) {
	held, byID, seen := map[string]bool{}, map[string][]string{}, map[string]int{}
	for _, call := range calls {
		if id := callID(call.GetId()); id != "" && call.GetUid() != "" {
			held[id] = true
		}
	}
	for _, call := range stored {
		if id := callID(call.GetId()); id != "" {
			byID[id] = append(byID[id], call.GetUid())
		}
	}
	for _, call := range calls {
		id := callID(call.GetId())
		if call == nil || id == "" || held[id] {
			continue
		}
		if n := seen[id]; n < len(byID[id]) && byID[id][n] != "" {
			call.Uid = byID[id][n]
		}
		seen[id]++
	}
}

// pruneDisplay returns the display metadata of the row with the refusal notice and the data use of the replacement set where the plan
// changes them, each taken out when the replacement has none, and every other key as the row keeps it. Metadata that is no JSON object
// starts over from an empty one, and metadata left empty stores NULL
func pruneDisplay(ctx context.Context, tx *sql.Tx, plan prunePlan) (any, error) {
	var raw sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT display_metadata FROM messages WHERE id = ?`, plan.row.GetId()).Scan(&raw); err != nil {
		return nil, err
	}
	merged := map[string]json.RawMessage{}
	if raw.Valid && raw.String != "" {
		if json.Unmarshal([]byte(raw.String), &merged) != nil || merged == nil {
			merged = map[string]json.RawMessage{}
		}
	}
	if notice := plan.replacement.GetRefused(); plan.refused {
		delete(merged, "content_refused")
		if notice != "" {
			data, err := json.Marshal(map[string]string{"notice": notice})
			if err != nil {
				return nil, err
			}
			merged["content_refused"] = data
		}
	}
	if use := plan.replacement.GetDataUse(); plan.use {
		delete(merged, "data_use")
		if len(use) > 0 {
			data, err := json.Marshal(use)
			if err != nil {
				return nil, err
			}
			merged["data_use"] = data
		}
	}
	if len(merged) == 0 {
		return nil, nil
	}
	data, err := json.Marshal(merged)
	if err != nil {
		return nil, err
	}
	return string(data), nil
}

func (s *store) Rewritten(ctx context.Context, id string, held []*sessionsv1.Message) ([]int64, error) {
	if id == "" || len(held) == 0 {
		return nil, nil
	}
	// The compare only reads, so a disk I/O error of the passing state of the log reads it again
	var out []int64
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		var err error
		out, err = rewrittenRows(ctx, db, id, held)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// rewrittenRows is the compare of Rewritten on the caller's read or write, so a compaction runs it inside its own write and no row changes
// between the compare and the commit. A user, assistant or tool message names its row by its Id, else by its Uid when it carries a version:
// the newest active row of its role with that uid, since a compaction can leave a copy of a message active beside a newer one. A message
// with a version is compared by version, and one without by role, text as a load compares it, call id and tool calls (rowHoldsIdentity).
// Each id is returned once, in the order of the messages, and a row that is gone, inactive or in another session is not returned
func rewrittenRows(ctx context.Context, q querier, id string, held []*sessionsv1.Message) ([]int64, error) {
	var named []*sessionsv1.Message
	var ids []int64
	for _, m := range held {
		switch role := m.GetRole(); {
		case role != sessionsv1.Role_ROLE_USER && role != sessionsv1.Role_ROLE_ASSISTANT && role != sessionsv1.Role_ROLE_TOOL:
		case m.GetId() > 0:
			named, ids = append(named, m), append(ids, m.GetId())
		case m.GetUid() != "" && m.GetVersion() != "":
			named = append(named, m)
		}
	}
	stored := map[int64]*sessionsv1.Message{}
	for chunk := range slices.Chunk(ids, 900) {
		args := make([]any, 0, len(chunk)+1)
		args = append(args, id)
		for _, row := range chunk {
			args = append(args, row)
		}
		rows, err := query(ctx, q, `SELECT `+messageColumns+` FROM messages WHERE session_id = ? AND active = 1 AND id IN (`+marks(len(chunk))+`)`,
			args...)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			stored[row.GetId()] = row
		}
	}
	type uidKey struct {
		role sessionsv1.Role
		uid  string
	}
	byUID := map[uidKey]*sessionsv1.Message{}
	var out []int64
	for _, m := range named {
		row := stored[m.GetId()]
		if m.GetId() <= 0 {
			key := uidKey{m.GetRole(), m.GetUid()}
			found, read := byUID[key]
			if !read {
				rows, err := query(ctx, q, `SELECT `+messageColumns+` FROM messages WHERE session_id = ? AND active = 1 AND role = ? AND message_uid = ?
					ORDER BY id DESC LIMIT 1`, id, roles[key.role], key.uid)
				if err != nil {
					return nil, err
				}
				if len(rows) > 0 {
					found = rows[0]
				}
				byUID[key] = found
			}
			row = found
		}
		if row == nil || slices.Contains(out, row.GetId()) {
			continue
		}
		differs := m.GetVersion() != "" && m.GetVersion() != row.GetVersion()
		if m.GetVersion() == "" {
			same, err := rowHoldsIdentity(row, m.GetRole(), m.GetText(), m.GetToolCallId(), m.GetToolCalls())
			if err != nil {
				return nil, err
			}
			differs = !same
		}
		if differs {
			out = append(out, row.GetId())
		}
	}
	return out, nil
}
