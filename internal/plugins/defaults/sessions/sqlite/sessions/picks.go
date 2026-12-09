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

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// The verbs and bodies below keep the frozen launch settings of local conversations: the snapshot that a prepared commit is made against,
// the five policy commands that a receipted mutation commits, the policy operations that a session picked, the refresh of the settings of
// an idle session, the picks a viewer makes on a chat app, and the deferred slot that holds a model or reasoning pick a running turn held
// back. A body runs inside the write of the mutation that commits it and returns plain refusals from package fault, and every verb returns
// typed(err, session) for the session it acts on

// applied is what a command body hands the mutation that runs it
type applied struct {
	// revised are the sessions whose runtime revision the commit moves forward by one
	revised []string
	// fields are the fields of the result that the command answers with, set over the ones the mutation sets itself
	fields map[string]any
	// touched are the sessions whose rows the command wrote, which the watchers hear of once the write commits
	touched []string
	// owning is set when the command made a session that this process runs, which the registry hears of once the write commits
	owning bool
}

// announce tells the watchers of the sessions the command wrote, and the registry of a session this process took up, once the write that
// ran the command has committed
func (a applied) announce(s *store) {
	if len(a.touched) > 0 {
		s.changed(a.touched...)
	}
	if a.owning {
		s.registry.Owning()
	}
}

// sessionAndTarget returns the session and its target, once when they are the same session
func sessionAndTarget(session, target string) []string {
	if target == session {
		return []string{session}
	}
	return []string{session, target}
}

// noCommand reports whether c holds no command: nil, or a nil pointer to a command type
func noCommand(c authority.Command) bool {
	if c == nil {
		return true
	}
	value := reflect.ValueOf(c)
	return value.Kind() == reflect.Pointer && value.IsNil()
}

// plainJSON returns a value that jsonx.DecodeLoose read with every object as a map[string]any and every list as a []any, the form the maps
// that callers hand the store take, so a stored result reads back the way it was given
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

// storedMap reads stored JSON text the way Python's json.loads reads it, as an object, and false when the text is not a JSON object
func storedMap(text string) (map[string]any, bool) {
	decoded, err := jsonx.DecodeLoose([]byte(text))
	if err != nil {
		return nil, false
	}
	object, ok := plainJSON(decoded).(map[string]any)
	return object, ok
}

// receiptResult reads the result of a stored change receipt that replayReceipt returned. A result that is not a JSON object is
// storage_unavailable, because the store holds what it wrote
func receiptResult(raw json.RawMessage) (map[string]any, error) {
	result, ok := storedMap(string(raw))
	if !ok {
		return nil, fault.Refuse(fault.ReasonStorageUnavailable, "receipt_json", "the stored result of a change is not a JSON object")
	}
	return result, nil
}

// storeMutationReceipt stores the receipt of a committed change under its fingerprint key for the session the change named: the digest of
// the change and its result, the JSON object replayReceipt reads. A result with no canonical JSON form is invalid_params
func storeMutationReceipt(ctx context.Context, tx *sql.Tx, key, session, digest string, result map[string]any) error {
	text, err := authority.CanonicalObject(map[string]any{"digest": digest, "result": result})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO mutation_receipts (fingerprint, session_id, receipt_json, created_at) VALUES (?, ?, ?, ?)`, key,
		session, authority.StoredText(text), now())
	return err
}

// localSnapshot reads, inside the caller's write, the snapshot of the local conversation whose creation id is the session: its receipt in
// JSON form, the target that the lineage of the receipt validates to and the runtime revision of that target, with the stored receipt. A
// session without a receipt refuses runtime_coordination_required, a lineage that does not validate refuses storage_unavailable, and the
// session and its target must pass requireTargetAdvanceable, which also runs the owner check of each
func (s *store) localSnapshot(ctx context.Context, tx *sql.Tx, session string) (authority.LocalSnapshot, authority.Binding, error) {
	receipt, found, err := fullReceipt(ctx, tx, session)
	switch {
	case err != nil:
		return authority.LocalSnapshot{}, authority.Binding{}, err
	case !found:
		return authority.LocalSnapshot{}, authority.Binding{}, fault.Refuse(fault.ReasonCoordinationRequired, "session_id",
			"the session has no local receipt, so only the process that runs it can make this change")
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
			"the session that the receipt of the conversation targets is missing")
	case err != nil:
		return authority.LocalSnapshot{}, authority.Binding{}, err
	}
	snapshot := authority.LocalSnapshot{Receipt: receipt.Receipt(), Target: target, TargetRevision: authority.Revision(revision)}
	return snapshot, receipt, nil
}

// validatePrepared reads the snapshot of the conversation again inside the caller's write and checks the prepared commit against it: no
// prepared commit refuses runtime_coordination_required, and a snapshot that moved since the commit was prepared refuses revision_conflict
func (s *store) validatePrepared(ctx context.Context, tx *sql.Tx, session string, prepared *authority.PreparedMutation) (authority.LocalSnapshot,
	authority.Binding, error) {
	if prepared == nil {
		return authority.LocalSnapshot{}, authority.Binding{}, fault.Refuse(fault.ReasonCoordinationRequired, "prepared",
			"the change needs the commit that the process running the session prepares")
	}
	snapshot, receipt, err := s.localSnapshot(ctx, tx, session)
	if err != nil {
		return authority.LocalSnapshot{}, authority.Binding{}, err
	}
	if !snapshot.Equal(prepared.Snapshot) {
		return authority.LocalSnapshot{}, authority.Binding{}, fault.Refuse(fault.ReasonRevisionConflict, "snapshot",
			"the conversation changed after the commit was prepared")
	}
	return snapshot, receipt, nil
}

// commitPolicy validates the prepared commit and writes its policy as the frozen launch settings of the conversation, moving the runtime
// generation of the session forward. It returns the snapshot the commit was checked against and the new generation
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

// storePolicy writes the policy as the frozen launch settings in the receipt of the conversation whose creation id is the session, and
// moves the runtime generation of the session forward by one, so the next turn runs under the new settings. It returns that generation. A
// nil policy and a policy with no canonical JSON form are invalid_params
func storePolicy(ctx context.Context, tx *sql.Tx, session string, policy map[string]any) (authority.Generation, error) {
	if policy == nil {
		return 0, fault.Refuse(fault.ReasonInvalidParams, "policy", "the commit carries no launch settings")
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

// bumpGeneration moves the runtime generation of the session forward by one and returns it, refusing not_found for a missing session
func bumpGeneration(ctx context.Context, tx *sql.Tx, session string) (authority.Generation, error) {
	var generation int64
	err := tx.QueryRowContext(ctx, `UPDATE sessions SET runtime_generation = runtime_generation + 1 WHERE id = ? RETURNING runtime_generation`,
		session).Scan(&generation)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fault.Refuse(fault.ReasonNotFound, "session_id", "no session has this id")
	}
	return authority.Generation(generation), err
}

// policyOperation reports whether policyIn commits the operation: model, reasoning, workspace, editor_mcp and edit_policy, the commands
// that write the frozen launch settings the process running the session prepared
func policyOperation(operation string) bool {
	switch operation {
	case authority.OperationModel, authority.OperationReasoning, authority.OperationWorkspace, authority.OperationEditorMCP,
		authority.OperationEditPolicy:
		return true
	}
	return false
}

// policyIn commits a policy command inside the write of its mutation. It validates the prepared commit against the snapshot of the
// conversation whose creation id is the session, writes the prepared policy, moves the runtime generation of the session forward, and then
// runs what the command adds:
//
//   - model sets the model of the target to the model of the policy and the provider in its model settings to the provider the policy's
//     config_json names for the model, keeping every other setting, so the transcript and the cached prompt stay as they are. The deferred
//     slot of the session goes, because this pick is newer than a model pick waiting there, except that a level deferred beside a model
//     pick stays when this pick carries no level of its own
//   - reasoning takes the level out of the deferred slot, also the level inside a deferred model pick, and keeps the slot only while it
//     still holds a model pick
//   - workspace moves every row of the conversation and the target to the cwd of the policy with the git identity of the prepared commit,
//     replacing the branch and the repository root, never merging them, and counting a new git generation on each row
//   - editor_mcp and edit_policy answer with what the prepared commit and the command carry
//
// Every policy command moves the revision of the session and its target, and answers with execution_generation, the new generation. A
// command that is not a policy command, and a policy that lacks what the command reads, are invalid_params
func (s *store) policyIn(ctx context.Context, tx *sql.Tx, session string, command authority.Command,
	prepared *authority.PreparedMutation) (applied, error) {
	if noCommand(command) {
		return applied{}, fault.Refuse(fault.ReasonInvalidParams, "command", "the request carries no command")
	}
	parsed, err := authority.ParseMutation(command.Operation(), command.Payload())
	if err != nil {
		return applied{}, err
	}
	if !policyOperation(parsed.Operation()) {
		return applied{}, fault.Refuse(fault.ReasonInvalidParams, "operation", "the change does not write the launch settings")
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

// modelPicked runs what the model command adds after its policy is written: the model and provider of the target and the deferred slot of
// the session
func modelPicked(ctx context.Context, tx *sql.Tx, session, target string, pick authority.ModelPick, policy, fields map[string]any) error {
	model, ok := bindingText(policy["model"])
	if !ok {
		return fault.Refuse(fault.ReasonInvalidParams, "policy.model", "the prepared launch settings name no model")
	}
	config, _ := bindingText(policy["config_json"])
	settings, _ := storedMap(config)
	section, _ := settings["model"].(map[string]any)
	provider, named := section["provider"]
	if !named {
		return fault.Refuse(fault.ReasonInvalidParams, "policy.config_json", "the prepared launch settings name no provider for the model")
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

// reasoningPicked runs what the reasoning command adds after its policy is written: the deferred slot loses every level it holds, and it
// stays only while it still holds a model pick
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

// effortOf returns the level of the pick as its payload sends it, nil for a pick that returns the session to the level of its profile
func effortOf(pick authority.ReasoningPick) any {
	if pick.Effort == nil {
		return nil
	}
	return *pick.Effort
}

// workspacePicked runs what the workspace command adds after its policy is written: every row of the conversation and the target take the
// cwd of the policy and the git identity of the prepared commit. It returns the rows it wrote
func workspacePicked(ctx context.Context, tx *sql.Tx, session, target string, prepared *authority.PreparedMutation,
	fields map[string]any) ([]string, error) {
	cwd := prepared.Policy["cwd"]
	if _, ok := bindingText(cwd); !ok && jsonx.KindOf(cwd) != jsonx.KindNone {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "policy.cwd", "the cwd of the prepared launch settings is neither text nor null")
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

// orNull returns the text, and nil for an empty text, the way a result names a value the session does not have
func orNull(text string) any {
	if text == "" {
		return nil
	}
	return text
}

// conversationRows returns every row of the local conversation the session belongs to, from the querier: its creation id first, then each
// segment of the receipt's lineage without repeats, and the session alone when no receipt lineage holds it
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

// picksOn returns the policy operations, model, reasoning and workspace, that receipts of the session committed outside a deferral, below
// the revision before when it is set. The receipts stay with the session past its deletion, so they are the lasting record of what a user
// picked. To them it adds the picks the local receipt of the session records, which a branch copied from its parent with the parent's
// settings. A receipt that records none adds the picks of the branch receipt that made the session, read on the parent below the revision
// that branch committed at, through every branch before it. seen holds the sessions the walk read, so a chain that comes back ends there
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
			return nil, fault.Refuse(fault.ReasonStorageUnavailable, "picks_json", "the stored picks of a receipt are not a list of operations")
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

// branchedFrom finds the branch receipt that made the session: the session the branch was committed on and the revision it committed at,
// and false when the session is no branch or no branch receipt names it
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

// PolicyPicks returns, in one read, the policy operations that receipts of the session committed outside a deferral, with the picks its
// local receipt records, or else with the picks of its branch parent below the revision of the branch. The map is never nil.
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

// CommitRefreshedPolicy writes renewed over old as the frozen launch settings of an idle session in one write, the refresh its owner makes
// after a settings change: the epoch; the local snapshot; the session and its target idle; the stored settings equal to old and the
// runtime generation of the session equal to generation, else revision_conflict, so a change or a turn that came first wins. It writes
// renewed, moves the runtime generation forward by one and returns it.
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
			return fault.Refuse(fault.ReasonRevisionConflict, "policy", "the launch settings or the turn of the session moved since they were read")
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

// chatPickRow reads the runtime counters of the session a chat pick is fenced to: not_found for a missing session, revision_conflict when
// the revision is not the one the pick was offered at and stale_generation when a turn started since
func chatPickRow(ctx context.Context, q querier, session string, pick authority.ChatPick) (authority.Counters, error) {
	revision, generation, err := runtimeOf(ctx, q, session)
	switch {
	case err != nil:
		return authority.Counters{}, err
	case revision != pick.Revision:
		return authority.Counters{}, fault.Refuse(fault.ReasonRevisionConflict, "expected_revision", "the session changed after the pick was offered")
	case generation != pick.Generation:
		return authority.Counters{}, fault.Refuse(fault.ReasonStaleGeneration, "expected_generation", "a turn started after the pick was offered")
	}
	return authority.Counters{Revision: revision, Generation: generation}, nil
}

// PrepareChatPick returns, in one read, the stored receipt of an exact retry, or else the counters of the session the pick is fenced to:
// the epoch; the receipt under key, where another digest refuses admission_conflict; the session, not_found; the revision,
// revision_conflict; the generation, stale_generation. When the error is nil, exactly one of the two results is set.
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

// CommitChatPick runs the checks of PrepareChatPick in one write, then the owner check of the session, moves the revision of the session
// forward by one, and stores result with the key revision set to the new revision as the receipt, which it returns. An exact retry
// returns its stored receipt and writes nothing. The generation does not move.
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

// deferredSlot returns the deferred slot of the session read back as an object, with its stored text, and false when the session has
// none. A stored slot that is not a JSON object is storage_unavailable, because the store holds what it wrote
func deferredSlot(ctx context.Context, q querier, session string) (map[string]any, string, bool, error) {
	stored, found, err := meta(ctx, q, deferredPrefix+session)
	if err != nil || !found {
		return nil, "", false, err
	}
	slot, ok := storedMap(stored)
	if !ok {
		return nil, "", false, fault.Refuse(fault.ReasonStorageUnavailable, "deferred_pick", "the deferred pick of the session is not a JSON object")
	}
	return slot, stored, true, nil
}

// DeferPick keeps a model or reasoning pick that a running turn held back in the deferred slot of the session for the next turn boundary,
// with a receipt under key and digest from MutationKey over the counters the sender read. Before the write it runs DeferredPick.Check. In
// the write: the epoch; an exact retry returns its receipt; the session, not_found; the owner check of the session. The slot keeps the pick
// as its principal_id, request_id, payload and application_id, the request id DeferredRequest derives. A reasoning pick replaces the level
// in the slot, also the level a deferred model pick carries, and a model pick replaces the model and keeps an older level only when it
// carries none, so the slot never holds two levels. The receipt holds session_id, operation, status (DeferredStatus), the picked effort or
// model, where the model of a model pick is Shown when it is set, and the revision and execution_generation the session has, which the
// pick does not move.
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
			// This level is newer than the one picked with a deferred model
			if inner, ok := slot["payload"].(map[string]any); ok {
				delete(inner, "reasoning")
			}
			value = maps.Clone(slot)
			value["reasoning"] = held
			answer["effort"] = effortOf(c)
		case authority.ModelPick:
			// A level picked with this model is newer than a level deferred before it, which it drops, so committing the level of the
			// slot never strips the model's own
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

// DeferredPick returns, in one read, the deferred slot of the session with its stored text, and nil when it has none. A stored slot that
// is not a JSON object is storage_unavailable.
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

// ForgetDeferredPick deletes the deferred slot of the session in one write while it still holds exactly stored. It has no epoch fence.
func (s *store) ForgetDeferredPick(ctx context.Context, session, stored string) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM state_meta WHERE key = ? AND value = ?`, deferredPrefix+session, stored)
		return err
	})
	return typed(err, session)
}

// ReplaceDeferredPick stores pick in canonical JSON as the deferred slot of the session in one write while the slot still holds exactly
// stored, and returns that text whether it was stored or not, as the next compare token of the caller. It has no epoch fence, and a pick
// with no canonical JSON form is an invalid_params refusal before the write.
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

// MarkDeferredPickAsked stores the deferred slot of the session with awaiting_confirm set to confirm in one write, while the slot still
// holds exactly stored. It has no epoch fence, and a stored text that is not a JSON object is an invalid_params refusal before the write.
func (s *store) MarkDeferredPickAsked(ctx context.Context, session, stored, confirm string) error {
	slot, ok := storedMap(stored)
	if !ok {
		return fault.Refuse(fault.ReasonInvalidParams, "stored", "the deferred pick to mark is not a JSON object")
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
