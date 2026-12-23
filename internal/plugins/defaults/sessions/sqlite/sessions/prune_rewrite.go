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

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// RewritePruned updates pruned message rows in place for model visibility instead of rebuilding the tail
// of the transcript. Each modified row retains its ID and model position, leaves an archived display twin
// at its original slot, and validates row versions to prevent overwriting concurrent updates.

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
	// Restore caller UIDs and versions if a retry or failure rolls back the rewrite.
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

// rewritePrunedTx validates ownership, closed status, and all target rows before writing any changes,
// then merges patch into the session's model_config in the same transaction.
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
		// Reject duplicate rewrites targeting the same row.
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
	// Active row count is unchanged, so only recount when tool calls changed.
	if slices.ContainsFunc(plans, func(plan prunePlan) bool { return plan.calls }) {
		if err := recount(ctx, tx, id); err != nil {
			return 0, err
		}
	}
	return len(plans), nil
}

// pruneOpen rejects sessions ended by compression with *fault.CompressionClosed pointing to the chain tip.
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

// givenCalls returns a reset closure that restores pre-rewrite tool call UIDs if the transaction fails.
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

// prunePlan captures the matched row, replacement message, and modified columns/metadata fields for one rewrite.
type prunePlan struct {
	row, replacement *sessionsv1.Message
	columns          []prunedColumn
	calls, refused   bool
	drawn            []string
}

// writes reports whether the rewrite produces any actual column or metadata change.
func (p prunePlan) writes() bool {
	return len(p.columns) > 0 || p.calls || p.refused || len(p.drawn) > 0
}

// planPrune resolves the target row, verifies role compatibility, and computes the changed columns against pruneBase.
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
		drawn: drawnChanged(before, replacement)}
	for i, column := range updated {
		if !samePruned(old[i].value, column.value) {
			plan.columns = append(plan.columns, column)
		}
	}
	return plan, nil
}

// pruneBase constructs the comparison baseline from Before (or Original) with Original's text and tool calls overlaid.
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

// pruneTarget resolves the single active assistant/tool row targeted by change and checks version or content identity.
// Missing or ambiguous matches return fault.ErrPruneRowUnresolved; inactive, cross-session, or modified rows return fault.ErrPruneRowStale.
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
			LIMIT 1`, session, roles()[role], uid)
		// If no active row matches this UID, another writer replaced or removed it.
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

// pruneIDs executes a query selecting message IDs and returns them as a slice.
func pruneIDs(ctx context.Context, tx *sql.Tx, text string, args ...any) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, text, args...)
	if err != nil {
		return nil, err
	}
	return collectIDs(rows)
}

// pruneCallRows returns active assistant row IDs in session matching the ordered tool call IDs in calls.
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

// pruneTextRows returns active row IDs in session matching the normalized loadedText of text.
func pruneTextRows(ctx context.Context, tx *sql.Tx, session string, role sessionsv1.Role, text string) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, COALESCE(content, '') FROM messages WHERE session_id = ? AND active = 1 AND role = ?`, session,
		roles()[role])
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

// pruneCallIDs returns the provider tool call IDs in slice order.
func pruneCallIDs(calls []*sessionsv1.ToolCall) []string {
	out := make([]string, len(calls))
	for i, call := range calls {
		out[i] = call.GetId()
	}
	return out
}

// rowHoldsIdentity reports whether row matches the expected role, normalized text, call ID, and encoded tool calls.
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

// prunedColumn pairs a mutable column name with its encoded database value.
type prunedColumn struct {
	name  string
	value any
}

// prunedColumns extracts mutable payload columns and serialized tool calls in fixed order,
// leaving row identity, ordering, admission, and state columns untouched.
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

// samePruned compares two column values using byte equality for blobs.
func samePruned(a, b any) bool {
	if x, ok := a.([]byte); ok {
		y, ok := b.([]byte)
		return ok && bytes.Equal(x, y)
	}
	return a == b
}

// twinColumns returns quoted message column names copied verbatim into archived display twins.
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

// rewritePrunedRow archives an immutable display twin at the row's display slot, updates the live row
// in place as model_only, preserves existing tool call UIDs, and stamps stored identity onto replacement.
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
	// Move user-visible reactions from the live row to the archived display twin.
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
	if plan.refused || len(plan.drawn) > 0 {
		storeDrawn(replacement)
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

// keepCallUIDs preserves stored tool call UIDs matched per call ID occurrence when omitted from replacement calls.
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

// pruneDisplay updates content_refused and drawn fields in display_meta while preserving existing keys (e.g., unread excerpt marks).
func pruneDisplay(ctx context.Context, tx *sql.Tx, plan prunePlan) (any, error) {
	merged, _, err := heldDisplay(ctx, tx, plan.row.GetId())
	if err != nil {
		return nil, err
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
	if err := setDrawn(merged, plan.replacement, plan.drawn...); err != nil {
		return nil, err
	}
	return displayValue(merged)
}

func (s *store) Rewritten(ctx context.Context, id string, held []*sessionsv1.Message) ([]int64, error) {
	if id == "" || len(held) == 0 {
		return nil, nil
	}
	// Compare is read-only, so retry transient SQLite disk I/O errors.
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

// rewrittenRows returns active message IDs in session that no longer match the caller's snapshot in held.
// Snapshot entries match by ID (or newest matching UID when versioned) and compare by version when present, otherwise by identity.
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
					ORDER BY id DESC LIMIT 1`, id, roles()[key.role], key.uid)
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
