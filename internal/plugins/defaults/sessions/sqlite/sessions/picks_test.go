package sessions

import (
	"database/sql"
	"errors"
	"maps"
	"math"
	"slices"
	"testing"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// picksSession opens a store, starts an epoch, and reserves local conversation req-1, returning its session ID.
func picksSession(t *testing.T) (*store, authority.Epoch, string) {
	t.Helper()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "local")
	return st, epoch, reservedLocal(t, st, epoch, localBinding("req-1")).Session
}

// snapshotIn reads the session's localSnapshot inside a write transaction, failing on error.
func snapshotIn(t *testing.T, st *store, session string) authority.LocalSnapshot {
	t.Helper()
	var snapshot authority.LocalSnapshot
	err := st.write(t.Context(), func(tx *sql.Tx) error {
		var err error
		snapshot, _, err = st.localSnapshot(t.Context(), tx, session)
		return err
	})
	if err != nil {
		t.Fatalf("localSnapshot(%s): %v", session, err)
	}
	return snapshot
}

// policyRun commits a policy command inside a single store write.
func policyRun(t *testing.T, st *store, session string, command authority.Command, prepared *authority.PreparedMutation) (applied, error) {
	t.Helper()
	var out applied
	err := st.write(t.Context(), func(tx *sql.Tx) error {
		var err error
		out, err = st.policyIn(t.Context(), tx, session, command, prepared)
		return err
	})
	return out, err
}

// deferKey derives receipt key and digest for a deferred pick by uid:7 on session.
func deferKey(t *testing.T, session, request string, command authority.Command) (string, string) {
	t.Helper()
	generation := authority.Generation(0)
	key, digest, err := authority.MutationKey("uid:7", session, request, command.Operation(), command.Payload(), 0, &generation)
	if err != nil {
		t.Fatal(err)
	}
	return key, digest
}

// slotIs verifies deferred_pick equals want (nil expects empty).
func slotIs(t *testing.T, st *store, session string, want map[string]any) *authority.StoredPick {
	t.Helper()
	stored, err := st.DeferredPick(t.Context(), session)
	switch {
	case err != nil:
		t.Fatalf("DeferredPick: %v", err)
	case want == nil && stored != nil:
		t.Fatalf("deferred slot = %v, want nil", stored.Pick)
	case want != nil && (stored == nil || !jsonx.Equal(stored.Pick, want)):
		t.Fatalf("deferred slot = %+v, want %v", stored, want)
	}
	return stored
}

// pickReceipt inserts a mutation receipt for session under key.
func pickReceipt(t *testing.T, st *store, key, session string, result map[string]any) {
	t.Helper()
	text, err := authority.CanonicalObject(map[string]any{"digest": "d-" + key, "result": result})
	if err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `INSERT INTO mutation_receipts (fingerprint, session_id, receipt_json, created_at) VALUES (?, ?, ?, 1)`, key, session, text)
}

// picksStale verifies err is a typed *fault.Stale error with Kind == kind.
func picksStale(t *testing.T, err error, kind fault.StaleKind, what string) {
	t.Helper()
	var stale *fault.Stale
	if !errors.As(err, &stale) || stale.Kind != kind {
		t.Fatalf("%s: got %v, want typed %s refusal", what, err, kind)
	}
}

// picksWrite verifies call rolls back cleanly on trigger failure and then commits in 1 write with 0 external reads
// (upstream test_runtime_picks.py assert_one_write).
func picksWrite(t *testing.T, st *store, what, event string, call func() error) {
	t.Helper()
	fencedExec(t, st, `CREATE TRIGGER picks_refused `+event+` BEGIN SELECT RAISE(ABORT, 'the write was refused for the test'); END`)
	before := localDump(t, st)
	if err := call(); err == nil {
		t.Fatalf("%s succeeded despite %s trigger failure", what, event)
	}
	if localDump(t, st) != before {
		t.Fatalf("%s mutated state despite %s rollback", what, event)
	}
	fencedExec(t, st, `DROP TRIGGER picks_refused`)
	reads, writes := budgetOf(st.path).stats().Reads, st.writes.Load()
	if err := call(); err != nil {
		t.Fatalf("%s after dropping trigger: %v", what, err)
	}
	if n := st.writes.Load() - writes; n != 1 {
		t.Fatalf("%s executed %d writes, want 1", what, n)
	}
	if n := budgetOf(st.path).stats().Reads - reads; n != 0 {
		t.Fatalf("%s performed %d reads outside write, want 0", what, n)
	}
}

// DeferPick writes slot and receipt idempotently, preserves prior deferred effort only when model pick omits it, supports CAS
// slot operations without affecting PolicyPicks (upstream test_runtime_picks.py).
func TestDeferPickKeepsOneSlot(t *testing.T) {
	t.Parallel()
	st, epoch, id := picksSession(t)
	ctx := t.Context()
	model := authority.DeferredPick{Command: authority.ModelPick{Model: "model-a", Reasoning: "high"}, Principal: "uid:7", Request: "pick-1"}
	key, digest := deferKey(t, id, "pick-1", model.Command)
	var answer map[string]any
	endsOneWrite(t, st, "a deferred model pick", func() {
		var err error
		if answer, err = st.DeferPick(ctx, epoch, key, digest, id, model); err != nil {
			t.Fatalf("DeferPick: %v", err)
		}
	})
	want := map[string]any{"session_id": id, "operation": "model", "status": authority.DeferredStatus, "model": "model-a", "revision": 0,
		"execution_generation": 0}
	if !jsonx.Equal(answer, want) {
		t.Fatalf("deferred pick receipt = %v, want %v", answer, want)
	}
	held := map[string]any{"principal_id": "uid:7", "request_id": "pick-1", "payload": map[string]any{"model": "model-a", "reasoning": "high"},
		"application_id": "deferred-pick:pick-1"}
	slotIs(t, st, id, held)
	again, err := st.DeferPick(ctx, epoch, key, digest, id, model)
	if err != nil || !jsonx.Equal(again, answer) {
		t.Fatalf("exact retry = %v, %v, want stored receipt", again, err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM mutation_receipts`); n != 1 {
		t.Fatalf("exact retry left %d receipts, want 1", n)
	}
	_, err = st.DeferPick(ctx, epoch, key, "another digest", id, model)
	refusedWith(t, err, fault.ReasonAdmissionConflict, "reused request id for different pick")
	_, err = st.DeferPick(ctx, epoch+100, key, digest, id, model)
	staleEpoch(t, err, "a deferred pick under an epoch nobody began")
	missingKey, missingDigest := deferKey(t, "nobody", "pick-9", model.Command)
	_, err = st.DeferPick(ctx, epoch, missingKey, missingDigest, "nobody", model)
	refusedWith(t, err, fault.ReasonNotFound, "deferred pick on missing session")
	_, err = st.DeferPick(ctx, epoch, key, digest, id, authority.DeferredPick{Command: authority.Workspace{Cwd: "/w"}, Principal: "uid:7",
		Request: "pick-2"})
	refusedWith(t, err, fault.ReasonInvalidParams, "unsupported deferred change kind")

	level := "low"
	reasoning := authority.DeferredPick{Command: authority.ReasoningPick{Effort: &level}, Principal: "uid:7", Request: "pick-3"}
	key, digest = deferKey(t, id, "pick-3", reasoning.Command)
	answer, err = st.DeferPick(ctx, epoch, key, digest, id, reasoning)
	if err != nil || answer["effort"] != "low" || answer["operation"] != "reasoning" {
		t.Fatalf("deferred reasoning pick = %v, %v", answer, err)
	}
	level3 := map[string]any{"principal_id": "uid:7", "request_id": "pick-3", "payload": map[string]any{"effort": "low"},
		"application_id": "deferred-pick:pick-3"}
	held["payload"] = map[string]any{"model": "model-a"}
	held["reasoning"] = level3
	earlier := slotIs(t, st, id, held)

	plain := authority.DeferredPick{Command: authority.ModelPick{Model: "model-b"}, Principal: "uid:7", Request: "pick-4", Shown: "model-default"}
	key, digest = deferKey(t, id, "pick-4", plain.Command)
	answer, err = st.DeferPick(ctx, epoch, key, digest, id, plain)
	if err != nil || answer["model"] != "model-default" {
		t.Fatalf("deferred model pick with Shown = %v, %v", answer, err)
	}
	stored := slotIs(t, st, id, map[string]any{"principal_id": "uid:7", "request_id": "pick-4", "payload": map[string]any{"model": "model-b"},
		"application_id": "deferred-pick:pick-4", "reasoning": level3})
	if picks, err := st.PolicyPicks(ctx, id); err != nil || len(picks) != 0 {
		t.Fatalf("PolicyPicks included deferred picks: %v, %v", picks, err)
	}

	// MarkDeferredPickAsked compares against the current serialized slot JSON.
	if err := st.MarkDeferredPickAsked(ctx, id, earlier.Stored, "confirm-1"); err != nil {
		t.Fatalf("MarkDeferredPickAsked with stale token: %v", err)
	}
	slotIs(t, st, id, stored.Pick)
	refusedWith(t, st.MarkDeferredPickAsked(ctx, id, "{not json", "confirm-1"), fault.ReasonInvalidParams, "invalid JSON compare token")
	refusedWith(t, st.MarkDeferredPickAsked(ctx, id, `["a list"]`, "confirm-1"), fault.ReasonInvalidParams, "non-object JSON compare token")
	endsOneWrite(t, st, "marking the slot asked", func() {
		if err := st.MarkDeferredPickAsked(ctx, id, stored.Stored, "confirm-1"); err != nil {
			t.Fatalf("MarkDeferredPickAsked: %v", err)
		}
	})
	asked := maps.Clone(stored.Pick)
	asked["awaiting_confirm"] = "confirm-1"
	stored = slotIs(t, st, id, asked)

	text, err := st.ReplaceDeferredPick(ctx, id, "a stale token", map[string]any{"request_id": "pick-5"})
	if err != nil || text != `{"request_id":"pick-5"}` {
		t.Fatalf("ReplaceDeferredPick with stale token = %q, %v", text, err)
	}
	slotIs(t, st, id, asked)
	_, err = st.ReplaceDeferredPick(ctx, id, stored.Stored, map[string]any{"request_id": math.NaN()})
	refusedWith(t, err, fault.ReasonInvalidParams, "non-canonical JSON pick")
	if text, err = st.ReplaceDeferredPick(ctx, id, stored.Stored, map[string]any{"request_id": "pick-5"}); err != nil {
		t.Fatalf("ReplaceDeferredPick: %v", err)
	}
	stored = slotIs(t, st, id, map[string]any{"request_id": "pick-5"})
	if stored.Stored != text {
		t.Fatalf("replaced slot = %q, want returned %q", stored.Stored, text)
	}
	if err := st.ForgetDeferredPick(ctx, id, "a stale token"); err != nil {
		t.Fatalf("ForgetDeferredPick with stale token: %v", err)
	}
	slotIs(t, st, id, map[string]any{"request_id": "pick-5"})
	endsOneWrite(t, st, "forgetting the slot", func() {
		if err := st.ForgetDeferredPick(ctx, id, text); err != nil {
			t.Fatalf("ForgetDeferredPick: %v", err)
		}
	})
	slotIs(t, st, id, nil)
}

// Deferred picks containing lone surrogates normalize cleanly to valid UTF-8 across defer, mark-asked, and replace steps
// (upstream test_runtime_admission.py test_a_stored_surrogate_payload_is_read_and_rewritten_by_every_later_step).
func TestDeferredPickKeepsALoneSurrogateThroughEveryStep(t *testing.T) {
	t.Parallel()
	st, epoch, id := picksSession(t)
	ctx := t.Context()
	model := "model-a \xed\xb3\x83"
	level := "high"
	for _, pick := range []authority.DeferredPick{
		{Command: authority.ModelPick{Model: model}, Principal: "uid:7", Request: "pick-1"},
		{Command: authority.ReasoningPick{Effort: &level}, Principal: "uid:7", Request: "level"},
	} {
		key, digest := deferKey(t, id, pick.Request, pick.Command)
		if _, err := st.DeferPick(ctx, epoch, key, digest, id, pick); err != nil {
			t.Fatalf("DeferPick(%s): %v", pick.Request, err)
		}
	}
	slot := slotIs(t, st, id, map[string]any{"principal_id": "uid:7", "request_id": "pick-1", "payload": map[string]any{"model": model},
		"application_id": "deferred-pick:pick-1", "reasoning": map[string]any{"principal_id": "uid:7", "request_id": "level",
			"payload": map[string]any{"effort": "high"}, "application_id": "deferred-pick:level"}})
	if !utf8.ValidString(slot.Stored) {
		t.Fatalf("slot stored as %q, want valid UTF-8", slot.Stored)
	}
	if err := st.MarkDeferredPickAsked(ctx, id, slot.Stored, "yes"); err != nil {
		t.Fatalf("MarkDeferredPickAsked: %v", err)
	}
	asked := maps.Clone(slot.Pick)
	asked["awaiting_confirm"] = "yes"
	stored := slotIs(t, st, id, asked)
	rest := maps.Clone(stored.Pick)
	delete(rest, "reasoning")
	text, err := st.ReplaceDeferredPick(ctx, id, stored.Stored, rest)
	if err != nil {
		t.Fatalf("ReplaceDeferredPick: %v", err)
	}
	if final := slotIs(t, st, id, rest); final.Stored != text || !utf8.ValidString(text) {
		t.Fatalf("replaced slot = %q, want returned valid UTF-8 %q", final.Stored, text)
	}
}

// PrepareChatPick and CommitChatPick enforce revision/generation fences, replay receipts idempotently, bump revision on commit,
// and count committed model picks toward PolicyPicks (upstream test_runtime_picks.py).
func TestChatPickCommitsUnderTheFences(t *testing.T) {
	t.Parallel()
	st, epoch, id := picksSession(t)
	ctx := t.Context()
	principal := authority.PrincipalMessaging.With("telegram")
	pick := authority.ChatPick{Request: "chat-1", Operation: "model", Payload: map[string]any{"model": "model-c"}}
	key, digest, err := authority.ChatPickKey(principal, id, pick)
	if err != nil {
		t.Fatal(err)
	}
	result, counters, err := st.PrepareChatPick(ctx, epoch, key, digest, id, pick)
	if err != nil || result != nil || counters == nil || *counters != (authority.Counters{}) {
		t.Fatalf("PrepareChatPick = %v, %v, %v, want counters 0, 0", result, counters, err)
	}
	moved := pick
	moved.Revision = 4
	_, _, err = st.PrepareChatPick(ctx, epoch, key, digest, id, moved)
	refusedWith(t, err, fault.ReasonRevisionConflict, "pick at stale revision")
	turned := pick
	turned.Generation = 2
	_, _, err = st.PrepareChatPick(ctx, epoch, key, digest, id, turned)
	refusedWith(t, err, fault.ReasonStaleGeneration, "pick before new turn")
	_, _, err = st.PrepareChatPick(ctx, epoch, key, digest, "nobody", pick)
	refusedWith(t, err, fault.ReasonNotFound, "pick on missing session")
	_, _, err = st.PrepareChatPick(ctx, epoch+100, key, digest, id, pick)
	staleEpoch(t, err, "a prepare under an epoch nobody began")
	_, err = st.CommitChatPick(ctx, epoch, key, digest, id, moved, map[string]any{"model": "model-c"})
	refusedWith(t, err, fault.ReasonRevisionConflict, "commit at stale revision")

	var committed map[string]any
	endsOneWrite(t, st, "a chat pick", func() {
		if committed, err = st.CommitChatPick(ctx, epoch, key, digest, id, pick, map[string]any{"session_id": id, "operation": "model",
			"model": "model-c"}); err != nil {
			t.Fatalf("CommitChatPick: %v", err)
		}
	})
	want := map[string]any{"session_id": id, "operation": "model", "model": "model-c", "revision": 1}
	if !jsonx.Equal(committed, want) {
		t.Fatalf("committed receipt = %v, want %v", committed, want)
	}
	for query, value := range map[string]string{
		`SELECT runtime_revision FROM sessions WHERE id = ?`:   "1",
		`SELECT runtime_generation FROM sessions WHERE id = ?`: "0",
	} {
		if got := fencedText(t, st, query, id); got != value {
			t.Fatalf("%s = %q, want %q", query, got, value)
		}
	}
	again, err := st.CommitChatPick(ctx, epoch, key, digest, id, pick, map[string]any{"model": "model-z"})
	if err != nil || !jsonx.Equal(again, want) {
		t.Fatalf("exact commit retry = %v, %v, want stored receipt", again, err)
	}
	result, counters, err = st.PrepareChatPick(ctx, epoch, key, digest, id, pick)
	if err != nil || counters != nil || !jsonx.Equal(result, want) {
		t.Fatalf("PrepareChatPick after commit = %v, %v, %v, want stored receipt", result, counters, err)
	}
	if got := fencedText(t, st, `SELECT runtime_revision FROM sessions WHERE id = ?`, id); got != "1" {
		t.Fatalf("exact retry changed revision to %s", got)
	}
	_, err = st.CommitChatPick(ctx, epoch, key, "another digest", id, pick, nil)
	refusedWith(t, err, fault.ReasonAdmissionConflict, "reused request id for different pick")
	late := authority.ChatPick{Request: "chat-2", Operation: "model", Payload: map[string]any{"model": "model-d"}}
	lateKey, lateDigest, err := authority.ChatPickKey(principal, id, late)
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.CommitChatPick(ctx, epoch, lateKey, lateDigest, id, late, nil)
	refusedWith(t, err, fault.ReasonRevisionConflict, "concurrent pick before commit")
	if picks, err := st.PolicyPicks(ctx, id); err != nil || !maps.Equal(picks, map[string]bool{"model": true}) {
		t.Fatalf("PolicyPicks = %v, %v, want model", picks, err)
	}
}

// Policy commands (model, reasoning, workspace, editor_mcp, edit_policy) validate prepared commits, bump generation 1..5,
// update target/deferred/workspace fields, and reject unprepared or conflicting mutations (upstream test_mutation_commands_contract.py:77-117).
func TestPolicyCommandsCommitThePreparedPolicy(t *testing.T) {
	t.Parallel()
	st, epoch, id := picksSession(t)
	ctx := t.Context()
	_, err := policyRun(t, st, id, authority.ModelPick{Model: "model-b"}, nil)
	refusedWith(t, err, fault.ReasonCoordinationRequired, "policy command without prepared commit")
	level := "low"
	for request, command := range map[string]authority.Command{"pick-1": authority.ModelPick{Model: "model-a"},
		"pick-2": authority.ReasoningPick{Effort: &level}} {
		key, digest := deferKey(t, id, request, command)
		if _, err := st.DeferPick(ctx, epoch, key, digest, id, authority.DeferredPick{Command: command, Principal: "uid:7",
			Request: request}); err != nil {
			t.Fatalf("DeferPick(%s): %v", request, err)
		}
	}
	snapshot := snapshotIn(t, st, id)
	if snapshot.Target != id || snapshot.TargetRevision != 0 || !jsonx.Equal(snapshot.Receipt["policy"], localBinding("req-1").Policy) {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	policy := map[string]any{"source": "tui", "request_json": `{"model":"model-a"}`, "model": "model-b", "cwd": "/work",
		"config_json": `{"model":{"provider":"vendor-b"}}`}
	out, err := policyRun(t, st, id, authority.ModelPick{Model: "model-b"}, &authority.PreparedMutation{Snapshot: snapshot, Policy: policy})
	if err != nil || !jsonx.Equal(out.fields, map[string]any{"model": "model-b", "provider": "vendor-b", "execution_generation": 1}) ||
		len(out.revised) != 1 || out.revised[0] != id {
		t.Fatalf("model command = %+v, %v", out, err)
	}
	for query, want := range map[string]string{
		`SELECT model FROM sessions WHERE id = ?`:                                                      "model-b",
		`SELECT json_extract(model_config, '$.provider') FROM sessions WHERE id = ?`:                   "vendor-b",
		`SELECT runtime_generation FROM sessions WHERE id = ?`:                                         "1",
		`SELECT json_extract(policy_json, '$.model') FROM session_receipts WHERE session_id = ?`:       "model-b",
		`SELECT json_extract(policy_json, '$.config_json') FROM session_receipts WHERE session_id = ?`: `{"model":{"provider":"vendor-b"}}`,
	} {
		if got := fencedText(t, st, query, id); got != want {
			t.Fatalf("%s = %q, want %q", query, got, want)
		}
	}
	slotIs(t, st, id, map[string]any{"reasoning": map[string]any{"principal_id": "uid:7", "request_id": "pick-2",
		"payload": map[string]any{"effort": "low"}, "application_id": "deferred-pick:pick-2"}})
	_, err = policyRun(t, st, id, authority.ReasoningPick{}, &authority.PreparedMutation{Snapshot: snapshot, Policy: policy})
	refusedWith(t, err, fault.ReasonRevisionConflict, "commit against stale snapshot")

	high := "high"
	out, err = policyRun(t, st, id, authority.ReasoningPick{Effort: &high}, &authority.PreparedMutation{Snapshot: snapshotIn(t, st, id),
		Policy: policy})
	if err != nil || !jsonx.Equal(out.fields, map[string]any{"effort": "high", "execution_generation": 2}) {
		t.Fatalf("reasoning command = %+v, %v", out, err)
	}
	slotIs(t, st, id, nil)

	policy["cwd"] = "/elsewhere"
	out, err = policyRun(t, st, id, authority.Workspace{Cwd: "/elsewhere"}, &authority.PreparedMutation{Snapshot: snapshotIn(t, st, id),
		Policy: policy, Git: authority.GitIdentity{Branch: "main"}})
	if err != nil || !jsonx.Equal(out.fields, map[string]any{"cwd": "/elsewhere", "branch": "main", "git_repo_root": nil,
		"execution_generation": 3}) {
		t.Fatalf("workspace command = %+v, %v", out, err)
	}
	for query, want := range map[string]string{
		`SELECT cwd FROM sessions WHERE id = ?`:                             "/elsewhere",
		`SELECT git_branch FROM sessions WHERE id = ?`:                      "main",
		`SELECT COALESCE(git_repo_root, 'none') FROM sessions WHERE id = ?`: "none",
		`SELECT git_metadata_generation FROM sessions WHERE id = ?`:         "1",
	} {
		if got := fencedText(t, st, query, id); got != want {
			t.Fatalf("%s = %q, want %q", query, got, want)
		}
	}

	out, err = policyRun(t, st, id, authority.EditorMCP{Fingerprint: "fp"}, &authority.PreparedMutation{Snapshot: snapshotIn(t, st, id),
		Policy: policy, ToolsChanged: true, MCPServers: []string{"files"}})
	if err != nil || !jsonx.Equal(out.fields, map[string]any{"tools_changed": true, "mcp_servers": []any{"files"}, "execution_generation": 4}) {
		t.Fatalf("editor_mcp command = %+v, %v", out, err)
	}
	out, err = policyRun(t, st, id, authority.EditPolicy{Policy: authority.EditSession}, &authority.PreparedMutation{
		Snapshot: snapshotIn(t, st, id), Policy: policy})
	if err != nil || !jsonx.Equal(out.fields, map[string]any{"edit_approval_policy": "session", "execution_generation": 5}) {
		t.Fatalf("edit_policy command = %+v, %v", out, err)
	}

	bare := maps.Clone(policy)
	delete(bare, "config_json")
	_, err = policyRun(t, st, id, authority.ModelPick{Model: "model-c"}, &authority.PreparedMutation{Snapshot: snapshotIn(t, st, id),
		Policy: bare})
	refusedWith(t, err, fault.ReasonInvalidParams, "settings without provider")
	_, err = policyRun(t, st, id, authority.Rename{Title: "x"}, &authority.PreparedMutation{Snapshot: snapshotIn(t, st, id), Policy: policy})
	refusedWith(t, err, fault.ReasonInvalidParams, "non-policy command operation")
	if got := fencedText(t, st, `SELECT runtime_generation FROM sessions WHERE id = ?`, id); got != "5" {
		t.Fatalf("refused commands changed generation to %s", got)
	}
	fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
		VALUES ('w1', ?, 'compute', ?, 5, 'running', 'd')`, id, int64(epoch))
	err = st.write(ctx, func(tx *sql.Tx) error {
		_, _, err := st.localSnapshot(ctx, tx, id)
		return err
	})
	refusedWith(t, err, fault.ReasonSessionBusy, "snapshot while work running")
}

// CommitRefreshedPolicy updates idle session settings when old policy and generation match, rejecting stale or busy states
// (upstream test_runtime_retirement.py:48-51).
func TestCommitRefreshedPolicyNeedsTheReadSettings(t *testing.T) {
	t.Parallel()
	st, epoch, id := picksSession(t)
	ctx := t.Context()
	old := localBinding("req-1").Policy
	renewed := maps.Clone(old)
	renewed["model"] = "model-d"
	_, err := st.CommitRefreshedPolicy(ctx, epoch, id, map[string]any{"model": "model-x"}, renewed, 0)
	refusedWith(t, err, fault.ReasonRevisionConflict, "refresh with mismatched old policy")
	_, err = st.CommitRefreshedPolicy(ctx, epoch, id, old, renewed, 3)
	refusedWith(t, err, fault.ReasonRevisionConflict, "refresh with stale generation")
	_, err = st.CommitRefreshedPolicy(ctx, epoch+100, id, old, renewed, 0)
	staleEpoch(t, err, "a refresh under an epoch nobody began")
	fencedExec(t, st, `INSERT INTO admissions (admission_id, request_id, principal_id, session_id, lineage_json, payload_json, payload_digest,
		intent, status, created_at) VALUES ('a1', 'r1', 'uid:7', ?, '[]', '{}', 'd', 'queue', 'queued', 1)`, id)
	_, err = st.CommitRefreshedPolicy(ctx, epoch, id, old, renewed, 0)
	refusedWith(t, err, fault.ReasonSessionBusy, "refresh with queued input")
	fencedExec(t, st, `DELETE FROM admissions WHERE admission_id = 'a1'`)
	var next authority.Generation
	endsOneWrite(t, st, "a refresh", func() {
		if next, err = st.CommitRefreshedPolicy(ctx, epoch, id, old, renewed, 0); err != nil {
			t.Fatalf("CommitRefreshedPolicy: %v", err)
		}
	})
	if next != 1 {
		t.Fatalf("CommitRefreshedPolicy = %d, want 1", next)
	}
	for query, want := range map[string]string{
		`SELECT json_extract(policy_json, '$.model') FROM session_receipts WHERE session_id = ?`: "model-d",
		`SELECT runtime_generation FROM sessions WHERE id = ?`:                                   "1",
	} {
		if got := fencedText(t, st, query, id); got != want {
			t.Fatalf("%s = %q, want %q", query, got, want)
		}
	}
	_, err = st.CommitRefreshedPolicy(ctx, epoch, id, old, renewed, 1)
	refusedWith(t, err, fault.ReasonRevisionConflict, "second refresh against already-replaced settings")
}

// PolicyPicks aggregates non-deferred policy receipts with inherited receipt or ancestor branch picks
// (upstream test_runtime_picks.py, picks_on).
func TestPolicyPicksReadReceiptsAndBranches(t *testing.T) {
	t.Parallel()
	st, _, id := picksSession(t)
	ctx := t.Context()
	pickReceipt(t, st, "k1", id, map[string]any{"session_id": id, "operation": "workspace", "revision": 1})
	pickReceipt(t, st, "k2", id, map[string]any{"session_id": id, "operation": "model", "status": authority.DeferredStatus, "revision": 1})
	pickReceipt(t, st, "k3", id, map[string]any{"session_id": id, "operation": "rename", "revision": 2})
	pickReceipt(t, st, "k4", id, map[string]any{"session_id": "elsewhere", "operation": "reasoning", "revision": 2})
	picksAre := func(session string, want ...string) {
		t.Helper()
		picks, err := st.PolicyPicks(ctx, session)
		wanted := map[string]bool{}
		for _, operation := range want {
			wanted[operation] = true
		}
		if err != nil || !maps.Equal(picks, wanted) {
			t.Fatalf("PolicyPicks(%s) = %v, %v, want %v", session, picks, err, want)
		}
	}
	picksAre(id, "workspace")
	fencedExec(t, st, `UPDATE session_receipts SET picks_json = '["reasoning"]' WHERE session_id = ?`, id)
	picksAre(id, "workspace", "reasoning")

	child := "branch-child"
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, relation, parent_session_id, started_at)
		VALUES (?, 'default', 'tui', 'tui', 'branch', ?, 1)`, child, id)
	fencedExec(t, st, `INSERT INTO session_receipts (session_id, profile, principal_id, request_id, route, target_id, entry_json, policy_json,
		created_at) VALUES (?, 'default', 'uid:7', 'b1', 'route:b', ?, ?, '{}', 1)`, child, child, `{"session_id":"`+child+`"}`)
	pickReceipt(t, st, "k5", id, map[string]any{"session_id": id, "operation": "branch", "branched_session_id": child, "revision": 3})
	pickReceipt(t, st, "k6", id, map[string]any{"session_id": id, "operation": "model", "revision": 4})
	picksAre(id, "workspace", "reasoning", "model")
	picksAre(child, "workspace", "reasoning")
	fencedExec(t, st, `UPDATE session_receipts SET picks_json = '["model"]' WHERE session_id = ?`, child)
	picksAre(child, "model")
	picksAre("nobody")
	fencedExec(t, st, `UPDATE session_receipts SET picks_json = 'not a list' WHERE session_id = ?`, child)
	_, err := st.PolicyPicks(ctx, child)
	refusedWith(t, err, fault.ReasonStorageUnavailable, "unreadable stored picks")
}

// picksDefer calls DeferPick with derived deferKey and fails on error.
func picksDefer(t *testing.T, st *store, epoch authority.Epoch, session string, pick authority.DeferredPick) map[string]any {
	t.Helper()
	key, digest := deferKey(t, session, pick.Request, pick.Command)
	answer, err := st.DeferPick(t.Context(), epoch, key, digest, session, pick)
	if err != nil {
		t.Fatalf("DeferPick(%s): %v", pick.Request, err)
	}
	return answer
}

// Pick mutations execute in a single write with no extra reads and roll back cleanly on mid-transaction failure
// (upstream test_runtime_picks.py, test_runtime_retirement.py).
func TestPickWritesAreOneWriteEach(t *testing.T) {
	t.Parallel()
	st, epoch, id := picksSession(t)
	ctx := t.Context()
	model := authority.DeferredPick{Command: authority.ModelPick{Model: "model-b"}, Principal: "uid:7", Request: "pick-1"}
	key, digest := deferKey(t, id, "pick-1", model.Command)
	picksWrite(t, st, "a deferred pick", "BEFORE INSERT ON mutation_receipts", func() error {
		_, err := st.DeferPick(ctx, epoch, key, digest, id, model)
		return err
	})
	held := map[string]any{"principal_id": "uid:7", "request_id": "pick-1", "payload": map[string]any{"model": "model-b"},
		"application_id": "deferred-pick:pick-1"}
	stored := slotIs(t, st, id, held)
	picksWrite(t, st, "marking the slot asked", "BEFORE UPDATE ON state_meta", func() error {
		return st.MarkDeferredPickAsked(ctx, id, stored.Stored, "confirm-1")
	})
	held["awaiting_confirm"] = "confirm-1"
	stored = slotIs(t, st, id, held)
	replaced := map[string]any{"request_id": "pick-2"}
	picksWrite(t, st, "replacing the slot", "BEFORE UPDATE ON state_meta", func() error {
		_, err := st.ReplaceDeferredPick(ctx, id, stored.Stored, replaced)
		return err
	})
	stored = slotIs(t, st, id, replaced)
	picksWrite(t, st, "forgetting the slot", "BEFORE DELETE ON state_meta", func() error {
		return st.ForgetDeferredPick(ctx, id, stored.Stored)
	})
	slotIs(t, st, id, nil)

	principal := authority.PrincipalMessaging.With("telegram")
	pick := authority.ChatPick{Request: "chat-1", Operation: "model", Payload: map[string]any{"model": "model-c"}}
	chatKey, chatDigest, err := authority.ChatPickKey(principal, id, pick)
	if err != nil {
		t.Fatal(err)
	}
	picksWrite(t, st, "a chat pick", "BEFORE INSERT ON mutation_receipts", func() error {
		_, err := st.CommitChatPick(ctx, epoch, chatKey, chatDigest, id, pick, map[string]any{"model": "model-c"})
		return err
	})
	if got := fencedText(t, st, `SELECT runtime_revision FROM sessions WHERE id = ?`, id); got != "1" {
		t.Fatalf("chat pick changed revision to %s, want 1", got)
	}

	old := localBinding("req-1").Policy
	renewed := maps.Clone(old)
	renewed["model"] = "model-d"
	picksWrite(t, st, "a refresh", "BEFORE UPDATE OF runtime_generation ON sessions", func() error {
		_, err := st.CommitRefreshedPolicy(ctx, epoch, id, old, renewed, 0)
		return err
	})
	if got := fencedText(t, st, `SELECT json_extract(policy_json, '$.model') FROM session_receipts WHERE session_id = ?`, id); got != "model-d" {
		t.Fatalf("refresh stored model %q, want model-d", got)
	}
}

// Deferred slot edge cases: empty initially, mutation receipt replay ignoring Shown, stale retry preservation, partial effort
// retention, missing model validation, and canonical UTF-8 ReplaceDeferredPick (upstream test_runtime_picks_contract.py,
// test_caller_gap_authority_contract.py, test_session_mutation_model_busy.py).
func TestDeferredSlotKeepsTheNewestPick(t *testing.T) {
	t.Parallel()
	st, epoch, id := picksSession(t)
	ctx := t.Context()
	slotIs(t, st, id, nil)
	reset := authority.DeferredPick{Command: authority.ModelPick{Model: "model-r"}, Principal: "uid:7", Request: "m-reset", Shown: "model-default"}
	receipt := picksDefer(t, st, epoch, id, reset)
	if receipt["model"] != "model-default" {
		t.Fatalf("receipt with Shown model = %v", receipt)
	}
	shownAgain := reset
	shownAgain.Shown = "another-default"
	if again := picksDefer(t, st, epoch, id, shownAgain); !jsonx.Equal(again, receipt) {
		t.Fatalf("exact retry with different Shown = %v, want %v", again, receipt)
	}
	slotIs(t, st, id, map[string]any{"principal_id": "uid:7", "request_id": "m-reset", "payload": map[string]any{"model": "model-r"},
		"application_id": "deferred-pick:m-reset"})
	if found, err := st.HasMutationReceipt(ctx, "uid:7", id, "m-reset"); err != nil || !found {
		t.Fatalf("HasMutationReceipt of a deferred pick = %v, %v, want true", found, err)
	}

	level := "high"
	picksDefer(t, st, epoch, id, authority.DeferredPick{Command: authority.ReasoningPick{Effort: &level}, Principal: "uid:7", Request: "r-1"})
	picksDefer(t, st, epoch, id, authority.DeferredPick{Command: authority.ModelPick{Model: "model-n"}, Principal: "uid:7", Request: "m-new"})
	newest := map[string]any{"principal_id": "uid:7", "request_id": "m-new", "payload": map[string]any{"model": "model-n"},
		"application_id": "deferred-pick:m-new", "reasoning": map[string]any{"principal_id": "uid:7", "request_id": "r-1",
			"payload": map[string]any{"effort": "high"}, "application_id": "deferred-pick:r-1"}}
	slotIs(t, st, id, newest)
	if again := picksDefer(t, st, epoch, id, reset); !jsonx.Equal(again, receipt) {
		t.Fatalf("retry of older pick = %v, want stored %v", again, receipt)
	}
	slotIs(t, st, id, newest)
	picksDefer(t, st, epoch, id, authority.DeferredPick{Command: authority.ModelPick{Model: "model-l", Reasoning: "low"}, Principal: "uid:7",
		Request: "m-level"})
	slotIs(t, st, id, map[string]any{"principal_id": "uid:7", "request_id": "m-level", "payload": map[string]any{"model": "model-l",
		"reasoning": "low"}, "application_id": "deferred-pick:m-level"})
	empty := authority.DeferredPick{Command: authority.ModelPick{}, Principal: "uid:7", Request: "m-empty"}
	key, digest := deferKey(t, id, "m-empty", empty.Command)
	_, err := st.DeferPick(ctx, epoch, key, digest, id, empty)
	refusedWith(t, err, fault.ReasonInvalidParams, "model pick without model name")

	text, err := st.ReplaceDeferredPick(ctx, "nobody", "x", map[string]any{"b": 1, "a": map[string]any{"z": "é", "y": []any{2, 1}}})
	if want := "{\"a\":{\"y\":[2,1],\"z\":\"é\"},\"b\":1}"; err != nil || text != want {
		t.Fatalf("ReplaceDeferredPick = %q, %v, want %q", text, err, want)
	}
	slotIs(t, st, "nobody", nil)
}

// PrepareChatPick, CommitChatPick, and CommitRefreshedPolicy return typed *fault.Stale errors on revision/generation conflicts
// (upstream test_runtime_picks_contract.py).
func TestPickFencesRefuseTyped(t *testing.T) {
	t.Parallel()
	st, epoch, id := picksSession(t)
	ctx := t.Context()
	principal := authority.PrincipalMessaging.With("telegram")
	pick := authority.ChatPick{Request: "chat-1", Operation: "model", Payload: map[string]any{"model": "model-c"}}
	key, digest, err := authority.ChatPickKey(principal, id, pick)
	if err != nil {
		t.Fatal(err)
	}
	moved, turned := pick, pick
	moved.Revision, turned.Generation = 4, 2
	_, _, err = st.PrepareChatPick(ctx, epoch, key, digest, id, moved)
	picksStale(t, err, fault.RevisionConflict, "prepare at stale revision")
	_, _, err = st.PrepareChatPick(ctx, epoch, key, digest, id, turned)
	picksStale(t, err, fault.StaleGeneration, "prepare after new turn")
	_, err = st.CommitChatPick(ctx, epoch, key, digest, id, turned, nil)
	picksStale(t, err, fault.StaleGeneration, "commit after new turn")
	if _, err := st.CommitChatPick(ctx, epoch, key, digest, id, pick, map[string]any{"model": "model-c"}); err != nil {
		t.Fatalf("CommitChatPick: %v", err)
	}
	other := authority.ChatPick{Request: "chat-1", Operation: "model", Payload: map[string]any{"model": "model-o"}, Revision: 1}
	_, otherDigest, err := authority.ChatPickKey(principal, id, other)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = st.PrepareChatPick(ctx, epoch, key, otherDigest, id, other)
	refusedWith(t, err, fault.ReasonAdmissionConflict, "prepare reusing request id")
	late := authority.ChatPick{Request: "chat-2", Operation: "model", Payload: map[string]any{"model": "model-x"}}
	lateKey, lateDigest, err := authority.ChatPickKey(principal, id, late)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = st.PrepareChatPick(ctx, epoch, lateKey, lateDigest, id, late)
	picksStale(t, err, fault.RevisionConflict, "prepare of obsolete pick")

	old := localBinding("req-1").Policy
	renewed := maps.Clone(old)
	renewed["model"] = "model-d"
	_, err = st.CommitRefreshedPolicy(ctx, epoch, id, map[string]any{"model": "model-x"}, renewed, 0)
	picksStale(t, err, fault.RevisionConflict, "refresh with mismatched policy")
	_, err = st.CommitRefreshedPolicy(ctx, epoch, id, old, renewed, 3)
	picksStale(t, err, fault.RevisionConflict, "refresh at stale generation")
}

// localSnapshot rejects sessions without receipts as runtime_coordination_required, allows queued inputs, and rejects started inputs
// as session_busy (upstream test_runtime_picks_contract.py, test_target_advance_fence.py).
func TestLocalSnapshotFencesExecutingWorkOnly(t *testing.T) {
	t.Parallel()
	st, epoch, id := picksSession(t)
	ctx := t.Context()
	snapshotErr := func(session string) error {
		return st.write(ctx, func(tx *sql.Tx) error {
			_, _, err := st.localSnapshot(ctx, tx, session)
			return err
		})
	}
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('bare', 'default', 'tui', 'tui', 1)`)
	refusedWith(t, snapshotErr("bare"), fault.ReasonCoordinationRequired, "snapshot without receipt")
	fencedExec(t, st, `INSERT INTO admissions (admission_id, request_id, principal_id, session_id, lineage_json, payload_json, payload_digest,
		intent, status, created_at) VALUES ('a1', 'r1', 'uid:7', ?, '[]', '{}', 'd', 'queue', 'queued', 1)`, id)
	if snapshot := snapshotIn(t, st, id); snapshot.Target != id {
		t.Fatalf("snapshot with queued input targets %s, want %s", snapshot.Target, id)
	}
	fencedExec(t, st, `UPDATE admissions SET status = 'started', owner_epoch = ?, generation = 0, started_at = 1 WHERE admission_id = 'a1'`,
		int64(epoch))
	refusedWith(t, snapshotErr(id), fault.ReasonSessionBusy, "snapshot while input running")
}

// Post-reset policy commands bump revisions on both creation and target sessions, move workspace across rows, update target
// model/provider only, and supersede only matching deferred picks (upstream _runtime_picks.py, test_session_deferred_reasoning.py).
func TestPolicyCommandsReachTheWholeConversation(t *testing.T) {
	t.Parallel()
	st, epoch, id := picksSession(t)
	ctx := t.Context()
	reset, err := publishRun(t, st, func(tx *sql.Tx) (applied, error) { return st.resetIn(ctx, tx, id) })
	if err != nil {
		t.Fatalf("resetIn: %v", err)
	}
	child, _ := reset.fields["target_session_id"].(string)
	policy := map[string]any{"source": "tui", "request_json": `{"model":"model-a"}`, "model": "model-a", "cwd": "/moved",
		"config_json": `{"model":{"provider":"vendor-a"}}`}
	out, err := policyRun(t, st, id, authority.Workspace{Cwd: "/moved"}, &authority.PreparedMutation{Snapshot: snapshotIn(t, st, id),
		Policy: policy, Git: authority.GitIdentity{Branch: "topic", Root: "/repo"}})
	if err != nil || !slices.Equal(out.revised, []string{id, child}) || !slices.Equal(out.touched, []string{id, child}) ||
		!jsonx.Equal(out.fields, map[string]any{"cwd": "/moved", "branch": "topic", "git_repo_root": "/repo", "execution_generation": 2}) {
		t.Fatalf("workspace command = %+v, %v", out, err)
	}
	for _, row := range []string{id, child} {
		textsAre(t, st, map[string]string{
			`SELECT cwd FROM sessions WHERE id = ?`:                     "/moved",
			`SELECT git_branch FROM sessions WHERE id = ?`:              "topic",
			`SELECT git_repo_root FROM sessions WHERE id = ?`:           "/repo",
			`SELECT git_metadata_generation FROM sessions WHERE id = ?`: "1",
		}, row)
	}

	low, high := "low", "high"
	picksDefer(t, st, epoch, id, authority.DeferredPick{Command: authority.ReasoningPick{Effort: &low}, Principal: "uid:7", Request: "r-1"})
	picksDefer(t, st, epoch, id, authority.DeferredPick{Command: authority.ModelPick{Model: "model-q"}, Principal: "uid:7", Request: "m-1"})
	policy["model"], policy["config_json"] = "model-b", `{"model":{"provider":"vendor-b"}}`
	out, err = policyRun(t, st, id, authority.ModelPick{Model: "model-b", Reasoning: high}, &authority.PreparedMutation{
		Snapshot: snapshotIn(t, st, id), Policy: policy})
	if err != nil || !slices.Equal(out.revised, []string{id, child}) || !jsonx.Equal(out.fields, map[string]any{"model": "model-b",
		"provider": "vendor-b", "effort": "high", "execution_generation": 3}) {
		t.Fatalf("model command with level = %+v, %v", out, err)
	}
	slotIs(t, st, id, nil)
	textsAre(t, st, map[string]string{
		`SELECT model FROM sessions WHERE id = ?2`:                                       "model-b",
		`SELECT json_extract(model_config, '$.provider') FROM sessions WHERE id = ?2`:    "vendor-b",
		`SELECT json_extract(model_config, '$._reset_from') FROM sessions WHERE id = ?2`: id,
		`SELECT model FROM sessions WHERE id = ?1`:                                       "model-a",
	}, id, child)

	picksDefer(t, st, epoch, id, authority.DeferredPick{Command: authority.ModelPick{Model: "model-r", Reasoning: low}, Principal: "uid:7",
		Request: "m-2"})
	out, err = policyRun(t, st, id, authority.ReasoningPick{Effort: &high}, &authority.PreparedMutation{Snapshot: snapshotIn(t, st, id),
		Policy: policy})
	if err != nil || !jsonx.Equal(out.fields, map[string]any{"effort": "high", "execution_generation": 4}) {
		t.Fatalf("reasoning command = %+v, %v", out, err)
	}
	slotIs(t, st, id, map[string]any{"principal_id": "uid:7", "request_id": "m-2", "payload": map[string]any{"model": "model-r"},
		"application_id": "deferred-pick:m-2"})
}
