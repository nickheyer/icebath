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

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The bodies below are the mutation commands that publish a new target or a new route inside the write of their receipt: compress commits
// the summary that the process running the conversation prepared, in place or as a continuation; branch copies a local conversation into
// a new one with a route, a receipt and launch settings of its own; reset starts a new target for a local conversation, the /new that
// keeps its creation id. Each runs inside the write of the mutation that commits it and returns plain refusals from package fault

// mintTries is how many session ids a reset mints at most while each one it mints is held or retired
const mintTries = 8

// compressIn commits the summary that the process running the conversation prepared, inside the write of its mutation. It validates the
// prepared commit against the snapshot of the conversation whose creation id is the session. With InPlace set, the active messages of the
// target are folded away and the prepared messages are stored in their place, and the commit moves the revision of the session and its
// target. Otherwise the target closes for compression and a continuation that this process runs starts with the prepared messages, with
// the label and the cwd of the frozen settings and the model they name, and the receipt and the route of the conversation move to it,
// which moves the revision of the creation id. Then the runtime generation of the session moves forward. The result names the session the
// conversation targets now, the one it targeted before, the new generation, the count of the prepared messages and the summary, null when
// the commit made none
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
		if child, err = s.continueTx(ctx, tx, publication{parent: target, messages: list, model: model}); err != nil {
			return applied{}, err
		}
		label, _ := bindingText(receipt.Policy["source"])
		cwd, _ := bindingText(receipt.Policy["cwd"])
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET surface = COALESCE(NULLIF(?, ''), surface), cwd = COALESCE(NULLIF(?, ''), cwd)
			WHERE id = ?`, label, cwd, child); err != nil {
			return applied{}, err
		}
		// continueTx moved the receipt and the route of the conversation it found by the chat id of the target, which must be this one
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

// cloneMessages returns copies of the prepared messages, so every try of the write starts from the messages as the caller gave them and
// the caller's messages never carry the ids and stamps of a try that rolled back. An empty entry is invalid_params
func cloneMessages(list []*sessionsv1.Message) ([]*sessionsv1.Message, error) {
	out := make([]*sessionsv1.Message, len(list))
	for i, m := range list {
		if m == nil {
			return nil, fault.Refuse(fault.ReasonInvalidParams, "messages", "an entry of the prepared messages is empty")
		}
		out[i] = proto.Clone(m).(*sessionsv1.Message)
	}
	return out, nil
}

// receiptTarget returns the session that the receipt of the conversation whose creation id is the session targets now, and an empty text
// when the session holds no receipt
func receiptTarget(ctx context.Context, q querier, session string) (string, error) {
	var target string
	err := q.QueryRowContext(ctx, `SELECT target_id FROM session_receipts WHERE session_id = ?`, session).Scan(&target)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return target, err
}

// requireMoved refuses storage_unavailable unless the receipt of the conversation whose creation id is the session now targets the child,
// so a publication never closes the session a receipt targets without moving the receipt with it
func requireMoved(ctx context.Context, q querier, session, child string) error {
	target, err := receiptTarget(ctx, q, session)
	if err != nil {
		return err
	}
	if target != child {
		return fault.Refuse(fault.ReasonStorageUnavailable, "receipt", "the receipt of the conversation did not move to the new session")
	}
	return nil
}

// branchBoundary returns the highest message id that a branch of the target copies, with the highest place among the messages up to it.
// through names an active message of the target, which after a summary is the continuation whose ids the viewer was shown, and zero takes
// the newest active message, or none for a target without one. An assistant message takes the tool results that follow it, since they
// answer its calls. Messages stored later have higher ids and stay out, also those stored in the window of this commit. A through that is
// not an active message of the target is invalid_params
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
		return 0, 0, fault.Refuse(fault.ReasonInvalidParams, "through_message_id", "the message is not an active message of the conversation")
	case err != nil:
		return 0, 0, err
	case role != roles[sessionsv1.Role_ROLE_ASSISTANT]:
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
		if next != roles[sessionsv1.Role_ROLE_TOOL] {
			break
		}
		through, place = id, max(place, at)
	}
	return through, place, rows.Err()
}

// childPolicy returns the frozen launch settings of a branch: those of the parent, with the edit approval policy back at ask when the
// parent has one, since a branch starts at the default, and with the editor MCP servers that the prepared commit made under the scope of
// the child in place of the parent's, whose scope, borrowed credentials and live connections a copy would share. Without a prepared commit,
// a parent with editor MCP servers refuses runtime_coordination_required. With one, a child id other than the prepared one, or parent
// servers other than those the commit was prepared against, refuse revision_conflict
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
				"the conversation has editor MCP servers, so the process running it must prepare the servers of the branch")
		}
		return copied, nil
	}
	if child != prepared.Child || !sameServers(servers, prepared.ParentEditorMCP) {
		return nil, fault.Refuse(fault.ReasonRevisionConflict, "mcp_servers", "the branch or the editor MCP servers of the conversation changed after "+
			"the branch was prepared")
	}
	copied["editor_mcp_json"] = orNull(prepared.EditorMCP)
	copied["toolsets"] = toolsetList(prepared.Toolsets)
	copied["config_secret_ref"] = orNull(prepared.SecretRef)
	return copied, nil
}

// sameServers reports whether the editor MCP selection stored in the parent's settings is the one a branch was prepared against, where an
// empty prepared selection stands for none: an absent or null selection matches none, and a text matches the same text only
func sameServers(stored any, prepared string) bool {
	if jsonx.KindOf(stored) == jsonx.KindNone {
		return prepared == ""
	}
	text, ok := bindingText(stored)
	return ok && text == prepared
}

// toolsetList returns the toolsets of a prepared branch as the JSON list its settings keep, and nil when the commit names none
func toolsetList(toolsets []string) any {
	if toolsets == nil {
		return nil
	}
	return listOf(toolsets)
}

// branchIn copies a local conversation into a new local conversation inside the write of its mutation. The session is the creation id of
// the conversation, which must hold a receipt, else runtime_coordination_required, and the session and the target its receipt validates
// to must be idle. The id of the copy is LocalID of the receipt's profile and sender for the request id of the prepared commit, or for a
// fresh branch request id without one, and an id that is held or retired refuses. The copy takes the route agent:<profile>:local:dm:<id>
// under the profile the parent route names, which must be free, else admission_conflict, and the settings childPolicy gives. It is a new
// conversation that continues from the target with the label, model and cwd of those settings and keeps the prompt, tools, git identity,
// billing route, project and model settings of the target, without its goal, seats, client or reset mark. It copies the active messages of
// the target up to the boundary that through names with the folded messages shown before it, and records the highest id it copied. It
// takes the title the command names as a user title, or else the next title in the lineage of the target's title, or of branch, as a
// derived one. Its receipt records the picks of the parent, so a refresh of the copy keeps them as picks and not as defaults. The commit
// moves the revision of the session, and the result names the copy and how many active messages it copied
func (s *store) branchIn(ctx context.Context, tx *sql.Tx, session string, command authority.Branch,
	prepared *authority.PreparedMutation) (applied, error) {
	receipt, found, err := fullReceipt(ctx, tx, session)
	switch {
	case err != nil:
		return applied{}, err
	case !found:
		return applied{}, fault.Refuse(fault.ReasonCoordinationRequired, "session_id",
			"the session has no local receipt, so only the process that runs it can branch it")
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
		return applied{}, fault.Refuse(fault.ReasonAdmissionConflict, "route", "another session holds the route of the branch")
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
		started_at, cwd, git_branch, git_repo_root, billing_provider, billing_base_url, billing_mode, project_id, effort, speed, yolo)
		SELECT ?1, profile, source, COALESCE(NULLIF(?2, ''), surface), ?3, ?4, ?1, ?5, ?6, ?1, 'dm', thread_id, display_name, ?7, ?8,
		CASE WHEN json_valid(model_config) THEN json_remove(model_config, '$.`+goalKey+`', '$.`+sessions.SeatsKey+`', '$.`+sessions.ClientKey+`',
		'$.`+resetMarker+`') ELSE NULL END, system_prompt_hash, tool_names, tools_hash, id, ?9, COALESCE(NULLIF(?10, ''), cwd), git_branch,
		git_repo_root, billing_provider, billing_base_url, billing_mode, project_id, effort, speed, yolo FROM sessions WHERE id = ?11`,
		child, label, s.self(), sessions.RelationBranch, string(receipt.Principal), route, originText, textOrNull(policy["model"]), seconds(at),
		cwd, target)
	if err != nil {
		return applied{}, err
	}
	if n, err := made.RowsAffected(); err != nil {
		return applied{}, err
	} else if n != 1 {
		return applied{}, fault.Refuse(fault.ReasonStorageUnavailable, "lineage", "the session that the receipt of the conversation targets is missing")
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

// copyBranchMessages copies into the child every active message of the target up to the boundary that through names, with the folded
// messages that show before it, so the copy shows the history its parent showed there. Each copy keeps every column of its message but
// its id, its session and the message id of a chat app, since the copy is on no chat, and takes its display slot from the child's own
// ids. It counts the messages of the child again, records the highest id the child copied, 0 when it copied nothing, so the messages the
// branch writes itself are told apart, and returns how many active messages it copied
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

// branchTitle titles the child of a branch: the title the command names, when it is not empty, as a user title, and otherwise the next
// title in the lineage of the target's title, or of branch for an untitled target, as a derived one, so the child is a titled row of its own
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

// profileOfKey returns the profile whose namespace begins the route, the reverse of sessions.ChatNamespace: default for agent:main: and for
// a route outside the agent namespaces, main for agent:main~:, and the profile id that any other namespace names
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

// originProfile returns the profile that the origin of a routing entry names, and nil when it names none
func originProfile(entry map[string]any) any {
	origin, _ := entry["origin"].(map[string]any)
	return origin["profile"]
}

// localOrigin returns the origin of a local conversation in the JSON form a routing entry keeps it in: the local platform, the chat that
// is the session, a direct chat with the sender, and the profile it runs under when the profile is set
func localOrigin(chat string, principal authority.Principal, profile any) map[string]any {
	origin := map[string]any{"platform": "local", "chat_id": chat, "chat_name": nil, "chat_type": "dm", "user_id": string(principal),
		"user_name": nil, "thread_id": nil, "chat_topic": nil}
	if jsonx.Truthy(profile) {
		origin["profile"] = profile
	}
	return origin
}

// routeEntry returns the routing entry of a route in the JSON form the routing entries of receipts keep: the route and the session it
// targets, both stamps at the time given, the display name, platform and chat type, every count and mark at its starting value, and the
// origin when there is one. fresh marks the entry of a reset, whose first turn starts the chat over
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

// pyISO writes the time the way the routing entries stamp it, as Python's datetime.isoformat writes a local time without an offset: the
// date and time to the second, and the microseconds after them when they are not zero
func pyISO(at time.Time) string {
	at = at.Local()
	if at.Nanosecond()/1000 == 0 {
		return at.Format("2006-01-02T15:04:05")
	}
	return at.Format("2006-01-02T15:04:05.000000")
}

// resetIn starts a new target for a local conversation inside the write of its mutation, the /new that keeps the creation id, its frozen
// settings, its queue and its generation. The session is the creation id, which must hold a receipt, else runtime_coordination_required.
// First the unknown executions on the runtime lineage of the session that no admission reserved are discarded, in the same write, so a
// refusal after them rolls them back, and then the session and its target must pass requireTargetAdvanceable, where a queued input passes
// and runs on the new target. The new target takes a fresh id and an entry that keeps the route, origin, platform, chat type and display
// name of the receipt's entry and marks a fresh reset, and publishReset publishes it, which moves the revision of the creation id with
// the receipt. The result names the new target, the target before it and the new generation
func (s *store) resetIn(ctx context.Context, tx *sql.Tx, session string) (applied, error) {
	receipt, found, err := fullReceipt(ctx, tx, session)
	switch {
	case err != nil:
		return applied{}, err
	case !found:
		return applied{}, fault.Refuse(fault.ReasonCoordinationRequired, "session_id",
			"the session has no local receipt, so only the process that runs it can start it over")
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

// resetEntry returns the routing entry of the new target of a reset: the route, origin, platform, chat type and display name of the
// receipt's entry, the child as its session, both stamps at the time given, and the mark of a fresh reset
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

// freshID mints the id of a session that a command makes, minting again while a session holds the id or the id is retired, so a new
// session never takes an id in use or one that was deleted. It refuses admission_conflict when every try finds the id taken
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
	return "", fault.Refuse(fault.ReasonAdmissionConflict, "session_id", "every id minted for the new session is taken")
}

// publishReset publishes the reset continuation child of parent, the session the receipt targets, inside the caller's write: the one
// publication that a local /new and the reset command share. The child is made from the parent with the label, model and cwd of the
// frozen settings and with resetMarker naming the parent as its only model setting, and this process runs it; it starts a conversation of
// its own, so it keeps no turn lease of the parent and carries neither its pin, its archive flag nor its project, and it keeps the parent's
// billing route whole. The parent ends as a reset, which moves the conversation generation of its chat, and loses its owner; the receipt
// and the route move to the child with the entry; and the runtime generation of the creation id moves forward, which it returns. A child
// id that a session holds is admission_conflict, and a parent that the store lacks is storage_unavailable
func (s *store) publishReset(ctx context.Context, tx *sql.Tx, receipt authority.Binding, parent, child string,
	entry map[string]any) (authority.Generation, error) {
	var one int
	switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, child).Scan(&one); {
	case err == nil:
		return 0, fault.Refuse(fault.ReasonAdmissionConflict, "entry.session_id", "a session with the new id exists already")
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
		billing_mode, yolo)
		SELECT ?, profile, source, ?, ?, ?, ?, ?, account, effort, speed, route_from, user_id, session_key, chat_id, chat_type, thread_id,
		display_name, origin_json, transport_profile, ?, ?, tool_names, id, ?, COALESCE(?, cwd), git_branch, git_repo_root, billing_provider,
		billing_base_url, billing_mode, yolo FROM sessions WHERE id = ?`, child, source, s.self(), at, s.self(), child,
		textOrNull(receipt.Policy["model"]), marker, at, cwd, parent)
	if err != nil {
		return 0, err
	}
	if n, err := made.RowsAffected(); err != nil {
		return 0, err
	} else if n != 1 {
		return 0, fault.Refuse(fault.ReasonStorageUnavailable, "lineage", "the session that the receipt of the conversation targets is missing")
	}
	if _, err := endAndBump(ctx, tx, `UPDATE sessions SET ended_at = ?, end_reason = ?, owner = '', owner_since = NULL WHERE id = ?`,
		[]any{at, sessions.EndReset, parent}, parent, sessions.EndReset); err != nil {
		return 0, err
	}
	if err := advanceReceipt(ctx, tx, parent, child, entry); err != nil {
		return 0, err
	}
	return bumpGeneration(ctx, tx, receipt.Session)
}
