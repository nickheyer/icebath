package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Management of frozen launch settings for local conversations: local snapshots, policy commands (model, reasoning, workspace,
// editor_mcp, edit_policy), policy pick tracking, idle policy refreshes, chat pick commits, and deferred model/reasoning picks.
// Helper bodies execute inside mutation transactions returning fault refusals, while exported methods wrap errors with typed(err, session).

// applied stores updates returned by a command body to the enclosing mutation.
type applied struct {
	// revised lists sessions that increment runtime_revision by 1 on commit.
	revised []string
	// fields overrides result fields returned by the mutation.
	fields map[string]any
	// touched lists session IDs modified by the command for watcher notifications after commit.
	touched []string
	// owning marks sessions newly claimed by this process for registry notification after commit.
	owning bool
}

// announce notifies session watchers and the ownership registry after a command mutation commits.
func (a applied) announce(s *store) {
	if len(a.touched) > 0 {
		s.changed(a.touched...)
	}
	if a.owning {
		s.registry.Owning()
	}
}

// sessionAndTarget deduplicates session and target IDs when they refer to the same session.
func sessionAndTarget(session, target string) []string {
	if target == session {
		return []string{session}
	}
	return []string{session, target}
}

// noCommand reports whether c is nil or a typed nil command pointer.
func noCommand(c authority.Command) bool {
	if c == nil {
		return true
	}
	value := reflect.ValueOf(c)
	return value.Kind() == reflect.Pointer && value.IsNil()
}

// plainJSON converts jsonx.DecodeLoose values into plain maps and slices matching caller map types.
func plainJSON(v any) any {
	switch value := v.(type) {
	case *jsonx.Object:
		object := make(map[string]any, value.Len())
		for _, key := range value.Keys() {
			object[key] = plainJSON(value.Value(key))
		}
		return object
	case []any:
		list := make([]any, len(value))
		for i, item := range value {
			list[i] = plainJSON(item)
		}
		return list
	}
	return v
}

// storedMap parses JSON text as an object map, returning false if invalid or not a JSON object.
func storedMap(text string) (map[string]any, bool) {
	decoded, err := jsonx.DecodeLoose([]byte(text))
	if err != nil {
		return nil, false
	}
	object, ok := plainJSON(decoded).(map[string]any)
	return object, ok
}

// receiptResult decodes a stored mutation receipt's result JSON. Non-objects indicate storage corruption.
func receiptResult(raw json.RawMessage) (map[string]any, error) {
	result, ok := storedMap(string(raw))
	if !ok {
		return nil, fault.Refuse(fault.ReasonStorageUnavailable, "receipt_json", "stored mutation receipt result is not a JSON object")
	}
	return result, nil
}

// storeMutationReceipt persists a mutation receipt keyed by session and fingerprint with serialized JSON result.
func storeMutationReceipt(ctx context.Context, tx *sql.Tx, key, session, digest string, result map[string]any) error {
	text, err := authority.CanonicalObject(map[string]any{"digest": digest, "result": result})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO mutation_receipts (fingerprint, session_id, receipt_json, created_at) VALUES (?, ?, ?, ?)`, key,
		session, authority.StoredText(text), now())
	return err
}

// localSnapshot reads the local receipt, validates its lineage tip, checks target advanceability and ownership,
// and returns the snapshot with its target's runtime_revision.
func (s *store) localSnapshot(ctx context.Context, tx *sql.Tx, session string) (authority.LocalSnapshot, authority.Binding, error) {
	receipt, found, err := fullReceipt(ctx, tx, session)
	switch {
	case err != nil:
		return authority.LocalSnapshot{}, authority.Binding{}, err
	case !found:
		return authority.LocalSnapshot{}, authority.Binding{}, fault.Refuse(fault.ReasonCoordinationRequired, "session_id",
			"session has missing local receipt: only its owning process can modify it")
	}
	target, err := validTip(ctx, tx, receipt)
	if err != nil {
		return authority.LocalSnapshot{}, authority.Binding{}, err
	}
	if err := s.requireTargetAdvanceable(ctx, tx, sessionAndTarget(session, target)...); err != nil {
		return authority.LocalSnapshot{}, authority.Binding{}, err
	}
	var revision int64
	err = tx.QueryRowContext(ctx, `SELECT runtime_revision FROM sessions WHERE id = ?`, target).Scan(&revision)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return authority.LocalSnapshot{}, authority.Binding{}, fault.Refuse(fault.ReasonStorageUnavailable, "lineage",
			"target session from conversation receipt is missing")
	case err != nil:
		return authority.LocalSnapshot{}, authority.Binding{}, err
	}
	snapshot := authority.LocalSnapshot{Receipt: receipt.Receipt(), Target: target, TargetRevision: authority.Revision(revision)}
	return snapshot, receipt, nil
}

// validatePrepared re-reads the conversation snapshot inside the write and verifies it matches prepared.Snapshot.
func (s *store) validatePrepared(ctx context.Context, tx *sql.Tx, session string, prepared *authority.PreparedMutation) (authority.LocalSnapshot,
	authority.Binding, error) {
	if prepared == nil {
		return authority.LocalSnapshot{}, authority.Binding{}, fault.Refuse(fault.ReasonCoordinationRequired, "prepared",
			"prepared commit is required from the owning process")
	}
	snapshot, receipt, err := s.localSnapshot(ctx, tx, session)
	if err != nil {
		return authority.LocalSnapshot{}, authority.Binding{}, err
	}
	if !snapshot.Equal(prepared.Snapshot) {
		return authority.LocalSnapshot{}, authority.Binding{}, fault.Refuse(fault.ReasonRevisionConflict, "snapshot",
			"conversation state changed after commit was prepared")
	}
	return snapshot, receipt, nil
}

// commitPolicy validates prepared, stores its policy into the local receipt, advances execution_generation, and returns both.
func (s *store) commitPolicy(ctx context.Context, tx *sql.Tx, session string, prepared *authority.PreparedMutation) (authority.LocalSnapshot,
	authority.Generation, error) {
	snapshot, _, err := s.validatePrepared(ctx, tx, session, prepared)
	if err != nil {
		return authority.LocalSnapshot{}, 0, err
	}
	generation, err := storePolicy(ctx, tx, session, prepared.Policy)
	if err != nil {
		return authority.LocalSnapshot{}, 0, err
	}
	return snapshot, generation, nil
}

// storePolicy updates frozen launch settings in the conversation's local receipt and bumps runtime_generation by 1.
func storePolicy(ctx context.Context, tx *sql.Tx, session string, policy map[string]any) (authority.Generation, error) {
	if policy == nil {
		return 0, fault.Refuse(fault.ReasonInvalidParams, "policy", "commit policy must not be nil")
	}
	stored, err := authority.StoredObject(policy)
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE session_receipts SET policy_json = ? WHERE session_id = ?`, stored, session); err != nil {
		return 0, err
	}
	return bumpGeneration(ctx, tx, session)
}

// bumpGeneration increments runtime_generation by 1 for session and returns the new value, or not_found if missing.
func bumpGeneration(ctx context.Context, tx *sql.Tx, session string) (authority.Generation, error) {
	var generation int64
	err := tx.QueryRowContext(ctx, `UPDATE sessions SET runtime_generation = runtime_generation + 1 WHERE id = ? RETURNING runtime_generation`,
		session).Scan(&generation)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fault.Refuse(fault.ReasonNotFound, "session_id", "session not found")
	}
	return authority.Generation(generation), err
}

// policyOperation reports whether op is a policy command (model, reasoning, workspace, editor_mcp, or edit_policy).
func policyOperation(operation string) bool {
	switch operation {
	case authority.OperationModel, authority.OperationReasoning, authority.OperationWorkspace, authority.OperationEditorMCP,
		authority.OperationEditPolicy:
		return true
	}
	return false
}

// policyIn applies a policy command inside a mutation transaction: validating prepared commit, storing policy, bumping generation,
// and applying command-specific effects (model, reasoning, workspace, editor_mcp, edit_policy).
func (s *store) policyIn(ctx context.Context, tx *sql.Tx, session string, command authority.Command,
	prepared *authority.PreparedMutation) (applied, error) {
	if noCommand(command) {
		return applied{}, fault.Refuse(fault.ReasonInvalidParams, "command", "mutation request requires a command")
	}
	parsed, err := authority.ParseMutation(command.Operation(), command.Payload())
	if err != nil {
		return applied{}, err
	}
	if !policyOperation(parsed.Operation()) {
		return applied{}, fault.Refuse(fault.ReasonInvalidParams, "operation", "unsupported policy command operation")
	}
	snapshot, generation, err := s.commitPolicy(ctx, tx, session, prepared)
	if err != nil {
		return applied{}, err
	}
	revised := sessionAndTarget(session, snapshot.Target)
	out := applied{revised: revised, fields: map[string]any{"execution_generation": int64(generation)}, touched: slices.Clone(revised)}
	switch c := parsed.(type) {
	case authority.ModelPick:
		err = modelPicked(ctx, tx, session, snapshot.Target, c, prepared.Policy, out.fields)
	case authority.ReasoningPick:
		err = reasoningPicked(ctx, tx, session, c, out.fields)
	case authority.Workspace:
		var rows []string
		rows, err = workspacePicked(ctx, tx, session, snapshot.Target, prepared, out.fields)
		for _, row := range rows {
			if !slices.Contains(out.touched, row) {
				out.touched = append(out.touched, row)
			}
		}
	case authority.EditorMCP:
		servers := make([]any, len(prepared.MCPServers))
		for i, server := range prepared.MCPServers {
			servers[i] = server
		}
		out.fields["tools_changed"], out.fields["mcp_servers"] = prepared.ToolsChanged, servers
	case authority.EditPolicy:
		out.fields["edit_approval_policy"] = c.Policy
	}
	if err != nil {
		return applied{}, err
	}
	return out, nil
}

// modelPicked applies model and provider updates on target and updates any deferred pick slot.
func modelPicked(ctx context.Context, tx *sql.Tx, session, target string, pick authority.ModelPick, policy, fields map[string]any) error {
	model, ok := bindingText(policy["model"])
	if !ok {
		return fault.Refuse(fault.ReasonInvalidParams, "policy.model", "prepared launch settings require a model")
	}
	config, _ := bindingText(policy["config_json"])
	settings, _ := storedMap(config)
	section, _ := settings["model"].(map[string]any)
	provider, named := section["provider"]
	if !named {
		return fault.Refuse(fault.ReasonInvalidParams, "policy.config_json", "prepared launch settings require a provider for the model")
	}
	encoded, err := authority.Canonical(provider)
	if err != nil {
		return err
	}
	if err := reconfigure(ctx, tx, target, func(merged map[string]json.RawMessage) error {
		merged["provider"] = encoded
		return nil
	}); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET model = ? WHERE id = ?`, model, target); err != nil {
		return err
	}
	slot, _, found, err := deferredSlot(ctx, tx, session)
	if err != nil {
		return err
	}
	level := slot["reasoning"]
	if !found || pick.Reasoning != "" || level == nil {
		_, err = tx.ExecContext(ctx, `DELETE FROM state_meta WHERE key = ?`, deferredPrefix+session)
	} else {
		var kept string
		if kept, err = authority.StoredObject(map[string]any{"reasoning": level}); err == nil {
			_, err = tx.ExecContext(ctx, `UPDATE state_meta SET value = ? WHERE key = ?`, kept, deferredPrefix+session)
		}
	}
	if err != nil {
		return err
	}
	fields["model"], fields["provider"] = model, provider
	if pick.Reasoning != "" {
		fields["effort"] = pick.Reasoning
	}
	return nil
}

// reasoningPicked clears any deferred reasoning level on session while retaining deferred model picks without effort.
func reasoningPicked(ctx context.Context, tx *sql.Tx, session string, pick authority.ReasoningPick, fields map[string]any) error {
	slot, _, found, err := deferredSlot(ctx, tx, session)
	if err != nil {
		return err
	}
	if found {
		delete(slot, "reasoning")
		if payload, ok := slot["payload"].(map[string]any); ok {
			delete(payload, "reasoning")
		}
		if _, held := slot["application_id"]; held {
			var kept string
			if kept, err = authority.StoredObject(slot); err == nil {
				_, err = tx.ExecContext(ctx, `UPDATE state_meta SET value = ? WHERE key = ?`, kept, deferredPrefix+session)
			}
		} else {
			_, err = tx.ExecContext(ctx, `DELETE FROM state_meta WHERE key = ?`, deferredPrefix+session)
		}
		if err != nil {
			return err
		}
	}
	fields["effort"] = effortOf(pick)
	return nil
}

// effortOf extracts the serialized reasoning effort level, or nil when resetting to profile default.
func effortOf(pick authority.ReasoningPick) any {
	if pick.Effort == nil {
		return nil
	}
	return *pick.Effort
}

// workspacePicked updates cwd and git metadata on all conversation rows and target, returning modified session IDs.
func workspacePicked(ctx context.Context, tx *sql.Tx, session, target string, prepared *authority.PreparedMutation,
	fields map[string]any) ([]string, error) {
	cwd := prepared.Policy["cwd"]
	if _, ok := bindingText(cwd); !ok && jsonx.KindOf(cwd) != jsonx.KindNone {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "policy.cwd", "prepared launch settings cwd must be a string or null")
	}
	rows, err := conversationRows(ctx, tx, session)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(rows, target) {
		rows = append(rows, target)
	}
	for _, row := range rows {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET cwd = ?, git_branch = NULLIF(?, ''), git_repo_root = NULLIF(?, ''),
			git_metadata_generation = git_metadata_generation + 1 WHERE id = ?`, textOrNull(cwd), prepared.Git.Branch, prepared.Git.Root, row); err != nil {
			return nil, err
		}
	}
	fields["cwd"], fields["branch"], fields["git_repo_root"] = textOrNull(cwd), orNull(prepared.Git.Branch), orNull(prepared.Git.Root)
	return rows, nil
}

// orNull returns s, or nil when s is empty.
func orNull(text string) any {
	if text == "" {
		return nil
	}
	return text
}

// conversationRows returns ordered unique session IDs for session's local conversation (creation ID first, then receipt lineage).
func conversationRows(ctx context.Context, q querier, session string) ([]string, error) {
	owner, err := receiptOwner(ctx, q, session)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT segment_id FROM session_receipt_segments WHERE owner_id = ? ORDER BY position`, owner)
	if err != nil {
		return nil, err
	}
	segments, err := collect(rows)
	if err != nil {
		return nil, err
	}
	if len(segments) == 0 {
		return []string{session}, nil
	}
	ids := []string{owner}
	for _, segment := range segments {
		if !slices.Contains(ids, segment) {
			ids = append(ids, segment)
		}
	}
	return ids, nil
}

// picksOn collects non-deferred model, reasoning, and workspace picks committed for session below before revision,
// combining receipt picks with ancestor branch picks up to each branch revision (cycle-guarded by seen).
func picksOn(ctx context.Context, q querier, session string, before *authority.Revision, seen map[string]bool) (map[string]bool, error) {
	seen[session] = true
	query := `SELECT DISTINCT json_extract(receipt_json, '$.result.operation') FROM mutation_receipts WHERE session_id = ?1
		AND json_valid(receipt_json) AND json_extract(receipt_json, '$.result.session_id') = ?1
		AND json_extract(receipt_json, '$.result.operation') IN (?2, ?3, ?4) AND COALESCE(json_extract(receipt_json, '$.result.status'), '') <> ?5`
	args := []any{session, authority.OperationModel, authority.OperationReasoning, authority.OperationWorkspace, authority.DeferredStatus}
	if before != nil {
		query += ` AND json_extract(receipt_json, '$.result.revision') < ?6`
		args = append(args, int64(*before))
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	operations, err := collect(rows)
	if err != nil {
		return nil, err
	}
	picked := map[string]bool{}
	for _, operation := range operations {
		picked[operation] = true
	}
	var recorded sql.NullString
	err = q.QueryRowContext(ctx, `SELECT picks_json FROM session_receipts WHERE session_id = ?`, session).Scan(&recorded)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return picked, nil
	case err != nil:
		return nil, err
	case recorded.Valid:
		var listed []string
		if err := json.Unmarshal([]byte(recorded.String), &listed); err != nil {
			return nil, fault.Refuse(fault.ReasonStorageUnavailable, "picks_json", "stored receipt picks_json is not a string array")
		}
		for _, operation := range listed {
			picked[operation] = true
		}
		return picked, nil
	}
	parent, revision, found, err := branchedFrom(ctx, q, session)
	if err != nil || !found || seen[parent] {
		return picked, err
	}
	inherited, err := picksOn(ctx, q, parent, &revision, seen)
	if err != nil {
		return nil, err
	}
	maps.Copy(picked, inherited)
	return picked, nil
}

// branchedFrom returns the parent session ID and revision for a session created by a branch mutation.
func branchedFrom(ctx context.Context, q querier, session string) (string, authority.Revision, bool, error) {
	var relation string
	err := q.QueryRowContext(ctx, `SELECT relation FROM sessions WHERE id = ?`, session).Scan(&relation)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", 0, false, nil
	case err != nil:
		return "", 0, false, err
	case relation != sessions.RelationBranch:
		return "", 0, false, nil
	}
	var parent sql.NullString
	var revision sql.NullInt64
	err = q.QueryRowContext(ctx, `SELECT json_extract(receipt_json, '$.result.session_id'), json_extract(receipt_json, '$.result.revision')
		FROM mutation_receipts WHERE json_valid(receipt_json) AND json_extract(receipt_json, '$.result.operation') = ?
		AND json_extract(receipt_json, '$.result.branched_session_id') = ? ORDER BY created_at LIMIT 1`, authority.OperationBranch,
		session).Scan(&parent, &revision)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", 0, false, nil
	case err != nil:
		return "", 0, false, err
	case !parent.Valid || !revision.Valid:
		return "", 0, false, nil
	}
	return parent.String, authority.Revision(revision.Int64), true, nil
}

// PolicyPicks returns committed non-deferred policy picks (plus inherited receipt/branch picks) as a non-nil map.
func (s *store) PolicyPicks(ctx context.Context, session string) (map[string]bool, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	picked, err := picksOn(ctx, db, session, nil, map[string]bool{})
	if err != nil {
		return nil, typed(err, session)
	}
	return picked, nil
}

// CommitRefreshedPolicy atomically updates idle frozen launch settings from old to renewed when generation matches
// and bumps runtime_generation by 1.
func (s *store) CommitRefreshedPolicy(ctx context.Context, epoch authority.Epoch, session string, old, renewed map[string]any,
	generation authority.Generation) (authority.Generation, error) {
	var next authority.Generation
	err := s.write(ctx, func(tx *sql.Tx) error {
		next = 0
		if err := s.fence(ctx, tx, epoch); err != nil {
			return err
		}
		snapshot, receipt, err := s.localSnapshot(ctx, tx, session)
		if err != nil {
			return err
		}
		if err := s.requireIdle(ctx, tx, sessionAndTarget(session, snapshot.Target)...); err != nil {
			return err
		}
		var current int64
		err = tx.QueryRowContext(ctx, `SELECT runtime_generation FROM sessions WHERE id = ?`, session).Scan(&current)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err != nil || old == nil || !jsonx.Equal(receipt.Policy, old) || authority.Generation(current) != generation {
			return fault.Refuse(fault.ReasonRevisionConflict, "policy", "launch settings or generation changed since read")
		}
		next, err = storePolicy(ctx, tx, session, renewed)
		return err
	})
	if err != nil {
		return 0, typed(err, session)
	}
	s.changed(session)
	return next, nil
}

// chatPickRow reads runtime_revision and execution_generation for chat pick validation.
func chatPickRow(ctx context.Context, q querier, session string, pick authority.ChatPick) (authority.Counters, error) {
	revision, generation, err := runtimeOf(ctx, q, session)
	switch {
	case err != nil:
		return authority.Counters{}, err
	case revision != pick.Revision:
		return authority.Counters{}, fault.Refuse(fault.ReasonRevisionConflict, "expected_revision", "session revision changed after pick was offered")
	case generation != pick.Generation:
		return authority.Counters{}, fault.Refuse(fault.ReasonStaleGeneration, "expected_generation", "new turn started after pick was offered")
	}
	return authority.Counters{Revision: revision, Generation: generation}, nil
}

// PrepareChatPick replays an exact retry receipt or validates counters for a chat pick.
func (s *store) PrepareChatPick(ctx context.Context, epoch authority.Epoch, key, digest, session string, pick authority.ChatPick) (map[string]any,
	*authority.Counters, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer done()
	if err := s.fence(ctx, db, epoch); err != nil {
		return nil, nil, typed(err, session)
	}
	replay, found, err := replayReceipt(ctx, db, key, digest)
	if err != nil {
		return nil, nil, typed(err, session)
	}
	if found {
		result, err := receiptResult(replay)
		if err != nil {
			return nil, nil, err
		}
		return result, nil, nil
	}
	counters, err := chatPickRow(ctx, db, session, pick)
	if err != nil {
		return nil, nil, typed(err, session)
	}
	return nil, &counters, nil
}

// CommitChatPick validates counters and ownership, bumps runtime_revision by 1, and stores and returns the receipt.
func (s *store) CommitChatPick(ctx context.Context, epoch authority.Epoch, key, digest, session string, pick authority.ChatPick,
	result map[string]any) (map[string]any, error) {
	var committed map[string]any
	var replayed bool
	err := s.write(ctx, func(tx *sql.Tx) error {
		committed, replayed = nil, false
		if err := s.fence(ctx, tx, epoch); err != nil {
			return err
		}
		replay, found, err := replayReceipt(ctx, tx, key, digest)
		if err != nil {
			return err
		}
		if found {
			replayed = true
			committed, err = receiptResult(replay)
			return err
		}
		if _, err := chatPickRow(ctx, tx, session, pick); err != nil {
			return err
		}
		if err := s.check(ctx, tx, session, false); err != nil {
			return err
		}
		var revision int64
		if err := tx.QueryRowContext(ctx, `UPDATE sessions SET runtime_revision = runtime_revision + 1 WHERE id = ? RETURNING runtime_revision`,
			session).Scan(&revision); err != nil {
			return err
		}
		committed = make(map[string]any, len(result)+1)
		maps.Copy(committed, result)
		committed["revision"] = revision
		return storeMutationReceipt(ctx, tx, key, session, digest, committed)
	})
	if err != nil {
		return nil, typed(err, session)
	}
	if !replayed {
		s.changed(session)
	}
	return committed, nil
}

// deferredSlot decodes the session's deferred_pick JSON object and raw text, or returns false if empty.
func deferredSlot(ctx context.Context, q querier, session string) (map[string]any, string, bool, error) {
	stored, found, err := meta(ctx, q, deferredPrefix+session)
	if err != nil || !found {
		return nil, "", false, err
	}
	slot, ok := storedMap(stored)
	if !ok {
		return nil, "", false, fault.Refuse(fault.ReasonStorageUnavailable, "deferred_pick", "stored deferred_pick is not a JSON object")
	}
	return slot, stored, true, nil
}

// DeferPick stores a model or reasoning pick in the session's deferred slot for the next turn boundary with a mutation receipt.
// Reasoning picks replace deferred effort, and model picks preserve prior effort only if no effort is included.
func (s *store) DeferPick(ctx context.Context, epoch authority.Epoch, key, digest, session string, pick authority.DeferredPick) (map[string]any,
	error) {
	if err := pick.Check(); err != nil {
		return nil, err
	}
	payload := pick.Command.Payload()
	command, err := authority.ParseMutation(pick.Command.Operation(), payload)
	if err != nil {
		return nil, err
	}
	held := map[string]any{"principal_id": string(pick.Principal), "request_id": pick.Request, "payload": payload,
		"application_id": authority.DeferredRequest(pick.Request)}
	var answer map[string]any
	err = s.write(ctx, func(tx *sql.Tx) error {
		answer = nil
		if err := s.fence(ctx, tx, epoch); err != nil {
			return err
		}
		replay, found, err := replayReceipt(ctx, tx, key, digest)
		if err != nil {
			return err
		}
		if found {
			answer, err = receiptResult(replay)
			return err
		}
		revision, generation, err := runtimeOf(ctx, tx, session)
		if err != nil {
			return err
		}
		if err := s.check(ctx, tx, session, false); err != nil {
			return err
		}
		slot, _, found, err := deferredSlot(ctx, tx, session)
		if err != nil {
			return err
		}
		if !found {
			slot = map[string]any{}
		}
		answer = map[string]any{"session_id": session, "operation": command.Operation(), "status": authority.DeferredStatus,
			"revision": int64(revision), "execution_generation": int64(generation)}
		var value map[string]any
		switch c := command.(type) {
		case authority.ReasoningPick:
			// Incoming reasoning level supersedes any level on a deferred model pick.
			if inner, ok := slot["payload"].(map[string]any); ok {
				delete(inner, "reasoning")
			}
			value = maps.Clone(slot)
			value["reasoning"] = held
			answer["effort"] = effortOf(c)
		case authority.ModelPick:
			// Incoming model pick's effort supersedes any previously deferred level so committing never overwrites it.
			value = maps.Clone(held)
			if level, kept := slot["reasoning"]; kept && c.Reasoning == "" {
				value["reasoning"] = level
			}
			answer["model"] = cmp.Or(pick.Shown, c.Model)
		}
		stored, err := authority.StoredObject(value)
		if err != nil {
			return err
		}
		if err := setMeta(ctx, tx, deferredPrefix+session, stored); err != nil {
			return err
		}
		return storeMutationReceipt(ctx, tx, key, session, digest, answer)
	})
	if err != nil {
		return nil, typed(err, session)
	}
	return answer, nil
}

// DeferredPick returns the decoded deferred_pick and raw stored text, or nil if unset.
func (s *store) DeferredPick(ctx context.Context, session string) (*authority.StoredPick, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	slot, stored, found, err := deferredSlot(ctx, db, session)
	if err != nil || !found {
		return nil, err
	}
	return &authority.StoredPick{Pick: slot, Stored: stored}, nil
}

// ForgetDeferredPick clears deferred_pick in one write if it still equals stored (no epoch fence).
func (s *store) ForgetDeferredPick(ctx context.Context, session, stored string) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM state_meta WHERE key = ? AND value = ?`, deferredPrefix+session, stored)
		return err
	})
	return typed(err, session)
}

// ReplaceDeferredPick atomically stores canonical JSON of pick when deferred_pick still equals stored (no epoch fence).
func (s *store) ReplaceDeferredPick(ctx context.Context, session, stored string, pick map[string]any) (string, error) {
	text, err := authority.StoredObject(pick)
	if err != nil {
		return "", err
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE state_meta SET value = ? WHERE key = ? AND value = ?`, text, deferredPrefix+session, stored)
		return err
	})
	if err != nil {
		return "", typed(err, session)
	}
	return text, nil
}

// MarkDeferredPickAsked atomically sets awaiting_confirm to confirm in deferred_pick when it still equals stored (no epoch fence).
func (s *store) MarkDeferredPickAsked(ctx context.Context, session, stored, confirm string) error {
	slot, ok := storedMap(stored)
	if !ok {
		return fault.Refuse(fault.ReasonInvalidParams, "stored", "stored deferred pick is not a JSON object")
	}
	slot["awaiting_confirm"] = confirm
	text, err := authority.StoredObject(slot)
	if err != nil {
		return err
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE state_meta SET value = ? WHERE key = ? AND value = ?`, text, deferredPrefix+session, stored)
		return err
	})
	return typed(err, session)
}
