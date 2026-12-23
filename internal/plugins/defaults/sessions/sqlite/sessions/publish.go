package sessions

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Receipted mutation publishers: compress commits prepared summaries (in place or via continuation),
// branch clones a local conversation with its route and policy, and reset (/new) creates a new target
// session under the existing root ID. All run inside receipt transactions and return package fault refusals.

// mintTries caps the number of ID generation attempts for reset/branch before failing.
const mintTries = 8

// compressIn commits a prepared summary mutation inside the caller's transaction, either compacting
// active messages in place or closing the target and advancing the conversation receipt to a continuation child.
func (s *store) compressIn(ctx context.Context, tx *sql.Tx, session string, prepared *authority.PreparedMutation) (applied, error) {
	snapshot, receipt, err := s.validatePrepared(ctx, tx, session, prepared)
	if err != nil {
		return applied{}, err
	}
	list, err := cloneMessages(prepared.Messages)
	if err != nil {
		return applied{}, err
	}
	target, child := snapshot.Target, snapshot.Target
	var out applied
	if prepared.InPlace {
		if err := s.compactTx(ctx, tx, compaction{session: target, through: math.MaxInt64, messages: list}); err != nil {
			return applied{}, err
		}
		out.revised = sessionAndTarget(session, target)
		out.touched = slices.Clone(out.revised)
	} else {
		model, _ := bindingText(receipt.Policy["model"])
		label, _ := bindingText(receipt.Policy["source"])
		cwd, _ := bindingText(receipt.Policy["cwd"])
		// Frozen source serves as the continuation's surface and default source when the parent source is empty.
		if child, err = s.continueTx(ctx, tx, publication{parent: target, messages: list, model: model, directory: cwd, surface: label}); err != nil {
			return applied{}, err
		}
		// Confirming the receipt moved to the continuation child.
		if err := requireMoved(ctx, tx, session, child); err != nil {
			return applied{}, err
		}
		out.touched = slices.Compact([]string{session, target, child})
		out.owning = true
	}
	generation, err := bumpGeneration(ctx, tx, session)
	if err != nil {
		return applied{}, err
	}
	out.fields = map[string]any{"target_session_id": child, "previous_target_session_id": target, "execution_generation": int64(generation),
		"message_count": int64(len(prepared.Messages)), "summary": orNull(prepared.Summary)}
	return out, nil
}

// cloneMessages deep-clones prepared messages so retries and rollbacks never mutate caller structs.
func cloneMessages(list []*sessionsv1.Message) ([]*sessionsv1.Message, error) {
	out := make([]*sessionsv1.Message, len(list))
	for i, m := range list {
		if m == nil {
			return nil, fault.Refuse(fault.ReasonInvalidParams, "messages", "prepared message entry is nil")
		}
		out[i] = proto.Clone(m).(*sessionsv1.Message)
	}
	return out, nil
}

// receiptTarget returns the current target session ID for session's receipt, or empty when missing.
func receiptTarget(ctx context.Context, q querier, session string) (string, error) {
	var target string
	err := q.QueryRowContext(ctx, `SELECT target_id FROM session_receipts WHERE session_id = ?`, session).Scan(&target)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return target, err
}

// requireMoved returns storage_unavailable if session's receipt target does not match child.
func requireMoved(ctx context.Context, q querier, session, child string) error {
	target, err := receiptTarget(ctx, q, session)
	if err != nil {
		return err
	}
	if target != child {
		return fault.Refuse(fault.ReasonStorageUnavailable, "receipt", "conversation receipt failed to move to new session")
	}
	return nil
}

// branchBoundary resolves the highest message ID and display slot included when branching up to through.
// through=0 selects the newest active message, and an assistant message includes following active tool results.
func branchBoundary(ctx context.Context, q querier, target string, through int64) (int64, int64, error) {
	if through == 0 {
		var newest int64
		if err := q.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM messages WHERE session_id = ? AND active = 1`, target).Scan(&newest); err != nil ||
			newest == 0 {
			return 0, 0, err
		}
		through = newest
	}
	var role string
	var place int64
	err := q.QueryRowContext(ctx, `SELECT role, COALESCE(display_slot, id) FROM messages WHERE id = ? AND session_id = ? AND active = 1`, through,
		target).Scan(&role, &place)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return 0, 0, fault.Refuse(fault.ReasonInvalidParams, "through_message_id", "message is not an active message in this conversation")
	case err != nil:
		return 0, 0, err
	case role != roles()[sessionsv1.Role_ROLE_ASSISTANT]:
		return through, place, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT id, role, COALESCE(display_slot, id) FROM messages WHERE session_id = ? AND active = 1 AND id > ?
		ORDER BY id`, target, through)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, at int64
		var next string
		if err := rows.Scan(&id, &next, &at); err != nil {
			return 0, 0, err
		}
		if next != roles()[sessionsv1.Role_ROLE_TOOL] {
			break
		}
		through, place = id, max(place, at)
	}
	return through, place, rows.Err()
}

// childPolicy builds launch settings for a branch, resetting edit_approval_policy to ask and substituting
// the prepared mutation's isolated editor MCP servers and toolsets when the parent configures editor MCP servers.
func childPolicy(policy map[string]any, child string, prepared *authority.PreparedMutation) (map[string]any, error) {
	copied := maps.Clone(policy)
	if copied == nil {
		copied = map[string]any{}
	}
	if _, set := copied["edit_approval_policy"]; set {
		copied["edit_approval_policy"] = authority.EditAsk
	}
	servers := copied["editor_mcp_json"]
	if prepared == nil {
		if jsonx.Truthy(servers) {
			return nil, fault.Refuse(fault.ReasonCoordinationRequired, "mcp_servers",
				"conversation has editor MCP servers, so the owning process must prepare branch servers")
		}
		return copied, nil
	}
	if child != prepared.Child || !sameServers(servers, prepared.ParentEditorMCP) {
		return nil, fault.Refuse(fault.ReasonRevisionConflict, "mcp_servers", "branch child or parent editor MCP servers changed since preparation")
	}
	copied["editor_mcp_json"] = orNull(prepared.EditorMCP)
	copied["toolsets"] = toolsetList(prepared.Toolsets)
	copied["config_secret_ref"] = orNull(prepared.SecretRef)
	return copied, nil
}

// sameServers reports whether stored editor MCP settings match the prepared baseline.
func sameServers(stored any, prepared string) bool {
	if jsonx.KindOf(stored) == jsonx.KindNone {
		return prepared == ""
	}
	text, ok := bindingText(stored)
	return ok && text == prepared
}

// toolsetList formats prepared branch toolsets for policy JSON, or returns nil when unset.
func toolsetList(toolsets []string) any {
	if toolsets == nil {
		return nil
	}
	return listOf(toolsets)
}

// branchIn forks a local conversation into a new standalone conversation inside the mutation transaction,
// copying messages through command.Through, inheriting prompt/tools/billing/model settings, assigning a title,
// and writing a local route and receipt for the child session.
func (s *store) branchIn(ctx context.Context, tx *sql.Tx, session string, command authority.Branch,
	prepared *authority.PreparedMutation) (applied, error) {
	receipt, found, err := fullReceipt(ctx, tx, session)
	switch {
	case err != nil:
		return applied{}, err
	case !found:
		return applied{}, fault.Refuse(fault.ReasonCoordinationRequired, "session_id",
			"session has missing local receipt: only the owning process can branch it")
	}
	target, err := validTip(ctx, tx, receipt)
	if err != nil {
		return applied{}, err
	}
	if err := s.requireIdle(ctx, tx, sessionAndTarget(session, target)...); err != nil {
		return applied{}, err
	}
	request := "branch:" + strs.Random(16)
	if prepared != nil {
		request = prepared.Request
	}
	child := authority.LocalID(receipt.Profile, receipt.Principal, request)
	policy, err := childPolicy(receipt.Policy, child, prepared)
	if err != nil {
		return applied{}, err
	}
	if err := createConflict(ctx, tx, child); err != nil {
		return applied{}, err
	}
	route := sessions.ChatKey(profileOfKey(receipt.Route), "local", "dm", child)
	var one int
	switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM gateway_routing WHERE scope = '' AND session_key = ?`, route).Scan(&one); {
	case err == nil:
		return applied{}, fault.Refuse(fault.ReasonAdmissionConflict, "route", "branch route is already owned by another session")
	case !errors.Is(err, sql.ErrNoRows):
		return applied{}, err
	}
	at := time.Now()
	origin := localOrigin(child, receipt.Principal, originProfile(receipt.Entry))
	entry := routeEntry(route, child, at, origin, "local", "dm", nil, false)
	originText, err := authority.StoredObject(origin)
	if err != nil {
		return applied{}, err
	}
	routed, err := authority.StoredObject(entry)
	if err != nil {
		return applied{}, err
	}
	label, _ := bindingText(policy["source"])
	cwd, _ := bindingText(policy["cwd"])
	made, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, profile, source, surface, created_by, relation, conversation_id, user_id, session_key,
		chat_id, chat_type, thread_id, display_name, origin_json, model, model_config, system_prompt_hash, tool_names, tools_hash, parent_session_id,
		started_at, cwd, git_branch, git_repo_root, billing_provider, billing_base_url, billing_mode, project_id, effort, speed, approval_mode)
		SELECT ?1, profile, source, COALESCE(NULLIF(?2, ''), surface), ?3, ?4, ?1, ?5, ?6, ?1, 'dm', thread_id, display_name, ?7, ?8,
		CASE WHEN json_valid(model_config) THEN json_remove(model_config, '$.`+goalKey+`', '$.`+sessions.SeatsKey+`', '$.`+sessions.ClientKey+`',
		'$.`+resetMarker+`') ELSE NULL END, system_prompt_hash, tool_names, tools_hash, id, ?9, COALESCE(NULLIF(?10, ''), cwd), git_branch,
		git_repo_root, billing_provider, billing_base_url, billing_mode, project_id, effort, speed, approval_mode FROM sessions WHERE id = ?11`,
		child, label, s.self(), sessions.RelationBranch, string(receipt.Principal), route, originText, textOrNull(policy["model"]), seconds(at),
		cwd, target)
	if err != nil {
		return applied{}, err
	}
	if n, err := made.RowsAffected(); err != nil {
		return applied{}, err
	} else if n != 1 {
		return applied{}, fault.Refuse(fault.ReasonStorageUnavailable, "lineage", "conversation receipt target session is missing")
	}
	copied, err := copyBranchMessages(ctx, tx, target, child, command.Through)
	if err != nil {
		return applied{}, err
	}
	if err := s.branchTitle(ctx, tx, target, child, command.Title); err != nil {
		return applied{}, err
	}
	picked, err := picksOn(ctx, tx, session, nil, map[string]bool{})
	if err != nil {
		return applied{}, err
	}
	picks, err := authority.Canonical(listOf(slices.Sorted(maps.Keys(picked))))
	if err != nil {
		return applied{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO gateway_routing (scope, session_key, entry_json, updated_at) VALUES ('', ?, ?, ?)`, route, routed,
		seconds(at)); err != nil {
		return applied{}, err
	}
	branched := authority.Binding{Profile: receipt.Profile, Principal: receipt.Principal, Request: request, Session: child, Route: route,
		Entry: entry, Policy: policy, Lineage: []string{child}}
	if err := writeReceipt(ctx, tx, branched, false, true); err != nil {
		return applied{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE session_receipts SET picks_json = ? WHERE session_id = ?`, string(picks), child); err != nil {
		return applied{}, err
	}
	return applied{revised: []string{session}, fields: map[string]any{"branched_session_id": child, "copied_messages": copied},
		touched: []string{session, child}}, nil
}

// copyBranchMessages copies active messages up to through (plus earlier compacted display rows) into child,
// clears chat-specific platform IDs, rebinds display slots, updates message counts, and records fork_after_row_id.
func copyBranchMessages(ctx context.Context, tx *sql.Tx, target, child string, through int64) (int64, error) {
	boundary, place, err := branchBoundary(ctx, tx, target, through)
	if err != nil {
		return 0, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT name FROM pragma_table_info('messages') WHERE name NOT IN ('id', 'session_id', 'display_slot',
		'platform_message_id') ORDER BY cid`)
	if err != nil {
		return 0, err
	}
	names, err := collect(rows)
	if err != nil {
		return 0, err
	}
	columns, selected := make([]string, len(names)), make([]string, len(names))
	for i, name := range names {
		columns[i], selected[i] = sqlitex.Quote(name), "src."+sqlitex.Quote(name)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO messages (session_id, `+strings.Join(columns, ", ")+`) SELECT ?, `+strings.Join(selected, ", ")+`
		FROM messages src WHERE src.session_id = ? AND ((src.active = 1 AND src.id <= ?) OR (src.active = 0 AND src.compacted = 1
		AND COALESCE(src.display_slot, src.id) <= ?)) ORDER BY src.id`, child, target, boundary, place); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE messages SET display_slot = (SELECT MIN(prior.id) FROM messages prior
		WHERE prior.session_id = messages.session_id AND prior.message_uid = messages.message_uid)
		WHERE session_id = ? AND id > (SELECT MIN(prior.id) FROM messages prior WHERE prior.session_id = messages.session_id
		AND prior.message_uid = messages.message_uid)`, child); err != nil {
		return 0, err
	}
	if err := recount(ctx, tx, child); err != nil {
		return 0, err
	}
	var copied int64
	err = tx.QueryRowContext(ctx, `UPDATE sessions SET fork_after_row_id = COALESCE((SELECT MAX(id) FROM messages WHERE session_id = ?1), 0)
		WHERE id = ?1 RETURNING message_count`, child).Scan(&copied)
	return copied, err
}

// branchTitle sets the child title to the explicit title when non-empty (TitleUser), or derives the next lineage title (TitleDerived).
func (s *store) branchTitle(ctx context.Context, tx *sql.Tx, target, child string, title *string) error {
	if title != nil && *title != "" {
		_, err := s.setTitle(ctx, tx, child, *title, sessions.TitleUser)
		return err
	}
	var profile, base string
	if err := tx.QueryRowContext(ctx, `SELECT profile, COALESCE(NULLIF(title, ''), 'branch') FROM sessions WHERE id = ?`, target).Scan(&profile,
		&base); err != nil {
		return err
	}
	next, err := nextTitle(ctx, tx, profile, base)
	if err != nil {
		return err
	}
	_, err = s.setTitle(ctx, tx, child, next, sessions.TitleDerived)
	return err
}

// profileOfKey returns the profile ID encoded in route's agent namespace, defaulting to "default".
func profileOfKey(route string) string {
	parts := strings.Split(route, ":")
	if len(parts) < 2 || parts[0] != "agent" {
		return "default"
	}
	switch parts[1] {
	case "", "main":
		return "default"
	case "main~":
		return "main"
	}
	return parts[1]
}

// originProfile extracts the optional profile field from a routing entry's origin map.
func originProfile(entry map[string]any) any {
	origin, _ := entry["origin"].(map[string]any)
	return origin["profile"]
}

// localOrigin builds the JSON origin map for a local direct-chat conversation.
func localOrigin(chat string, principal authority.Principal, profile any) map[string]any {
	origin := map[string]any{"platform": "local", "chat_id": chat, "chat_name": nil, "chat_type": "dm", "user_id": string(principal),
		"user_name": nil, "thread_id": nil, "chat_topic": nil}
	if jsonx.Truthy(profile) {
		origin["profile"] = profile
	}
	return origin
}

// routeEntry builds a gateway routing entry JSON object with initial zeroed counters and reset flags.
func routeEntry(route, session string, at time.Time, origin, platform, chatType, display any, fresh bool) map[string]any {
	stamp := pyISO(at)
	entry := map[string]any{
		"session_key": route, "session_id": session, "created_at": stamp, "updated_at": stamp, "display_name": display, "platform": platform,
		"chat_type": chatType, "metadata": map[string]any{}, "input_tokens": int64(0), "output_tokens": int64(0), "cache_read_tokens": int64(0),
		"cache_write_tokens": int64(0), "total_tokens": int64(0), "last_prompt_tokens": int64(0), "estimated_cost_usd": float64(0),
		"cost_status": "unknown", "expiry_finalized": false, "suspended": false, "resume_pending": false, "resume_reason": nil, "yolo": false,
		"yolo_toggle": nil, "last_resume_marked_at": nil, "active_turn_token": nil, "active_turn_started_at": nil, "is_fresh_reset": fresh,
		"was_auto_reset": false, "auto_reset_reason": nil, "reset_had_activity": false, "prev_session_id": nil,
	}
	if jsonx.Truthy(origin) {
		entry["origin"] = origin
	}
	return entry
}

// pyISO formats at as a naive local ISO-8601 timestamp matching Python's datetime.isoformat().
func pyISO(at time.Time) string {
	at = at.Local()
	if at.Nanosecond()/1000 == 0 {
		return at.Format("2006-01-02T15:04:05")
	}
	return at.Format("2006-01-02T15:04:05.000000")
}

// resetIn starts a new target session for a local conversation (/new) while preserving its root ID,
// frozen policy, input queue, and advancing its execution generation.
func (s *store) resetIn(ctx context.Context, tx *sql.Tx, session string) (applied, error) {
	receipt, found, err := fullReceipt(ctx, tx, session)
	switch {
	case err != nil:
		return applied{}, err
	case !found:
		return applied{}, fault.Refuse(fault.ReasonCoordinationRequired, "session_id",
			"session has missing local receipt: only the owning process can reset it")
	}
	target, err := validTip(ctx, tx, receipt)
	if err != nil {
		return applied{}, err
	}
	lineage, err := runtimeLineage(ctx, tx, session)
	if err != nil {
		return applied{}, err
	}
	if err := discardOrphans(ctx, tx, lineageIDs(lineage)); err != nil {
		return applied{}, err
	}
	if err := s.requireTargetAdvanceable(ctx, tx, sessionAndTarget(session, target)...); err != nil {
		return applied{}, err
	}
	child, err := freshID(ctx, tx)
	if err != nil {
		return applied{}, err
	}
	generation, err := s.publishReset(ctx, tx, receipt, target, child, resetEntry(receipt, child, time.Now()))
	if err != nil {
		return applied{}, err
	}
	if err := requireMoved(ctx, tx, session, child); err != nil {
		return applied{}, err
	}
	return applied{fields: map[string]any{"target_session_id": child, "previous_target_session_id": target,
		"execution_generation": int64(generation)}, touched: slices.Compact([]string{session, target, child}), owning: true}, nil
}

// resetEntry clones metadata fields from receipt.Entry into a fresh reset routing entry for child.
func resetEntry(receipt authority.Binding, child string, at time.Time) map[string]any {
	previous := receipt.Entry
	route, ok := bindingText(previous["session_key"])
	if !ok {
		route = receipt.Route
	}
	chatType, present := previous["chat_type"]
	if !present {
		chatType = "dm"
	}
	var platform any
	if jsonx.Truthy(previous["platform"]) {
		platform = previous["platform"]
	}
	var origin any
	if given, ok := previous["origin"].(map[string]any); ok {
		origin = given
	}
	return routeEntry(route, child, at, origin, platform, chatType, previous["display_name"], true)
}

// freshID generates an unused, unretired session ID, failing with admission_conflict after mintTries collisions.
func freshID(ctx context.Context, q querier) (string, error) {
	for range mintTries {
		id := sessions.NewID(time.Now(), sessions.DefaultHex)
		var one int
		err := q.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, id).Scan(&one)
		if err == nil {
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		retired, err := retiredIn(ctx, q, id)
		if err != nil {
			return "", err
		}
		if !retired {
			return id, nil
		}
	}
	return "", fault.Refuse(fault.ReasonAdmissionConflict, "session_id", "all generated session IDs are already in use")
}

// publishReset creates child as a reset continuation of parent inside the caller's transaction,
// closes parent with EndReset, advances the conversation receipt and route to child, and bumps execution generation.
func (s *store) publishReset(ctx context.Context, tx *sql.Tx, receipt authority.Binding, parent, child string,
	entry map[string]any) (authority.Generation, error) {
	var one int
	switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, child).Scan(&one); {
	case err == nil:
		return 0, fault.Refuse(fault.ReasonAdmissionConflict, "entry.session_id", "session with new ID already exists")
	case !errors.Is(err, sql.ErrNoRows):
		return 0, err
	}
	marker, err := authority.StoredObject(map[string]any{resetMarker: parent})
	if err != nil {
		return 0, err
	}
	source, _ := bindingText(receipt.Policy["source"])
	var cwd any
	if text, ok := bindingText(receipt.Policy["cwd"]); ok && text != "" {
		cwd = text
	}
	at := now()
	made, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, profile, source, surface, owner, owner_since, created_by, conversation_id,
		account, effort, speed, route_from, user_id, session_key, chat_id, chat_type, thread_id, display_name, origin_json, transport_profile,
		model, model_config, tool_names, parent_session_id, started_at, cwd, git_branch, git_repo_root, billing_provider, billing_base_url,
		billing_mode, approval_mode)
		SELECT ?, profile, source, ?, ?, ?, ?, ?, account, effort, speed, route_from, user_id, session_key, chat_id, chat_type, thread_id,
		display_name, origin_json, transport_profile, ?, ?, tool_names, id, ?, COALESCE(?, cwd), git_branch, git_repo_root, billing_provider,
		billing_base_url, billing_mode, approval_mode FROM sessions WHERE id = ?`, child, source, s.self(), at, s.self(), child,
		textOrNull(receipt.Policy["model"]), marker, at, cwd, parent)
	if err != nil {
		return 0, err
	}
	if n, err := made.RowsAffected(); err != nil {
		return 0, err
	} else if n != 1 {
		return 0, fault.Refuse(fault.ReasonStorageUnavailable, "lineage", "conversation receipt target session is missing")
	}
	if _, err := endAndBump(ctx, tx, `UPDATE sessions SET ended_at = ?, end_reason = ?, owner = '', owner_since = NULL, abandoned_by = ''
		WHERE id = ?`,
		[]any{at, sessions.EndReset, parent}, parent, sessions.EndReset); err != nil {
		return 0, err
	}
	if err := advanceReceipt(ctx, tx, parent, child, entry); err != nil {
		return 0, err
	}
	return bumpGeneration(ctx, tx, receipt.Session)
}
