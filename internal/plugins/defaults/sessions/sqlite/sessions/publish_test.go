package sessions

import (
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// publishMessage inserts an active or compacted message into session and returns its row ID.
func publishMessage(t *testing.T, st *store, session, role string, active, compacted bool) int64 {
	t.Helper()
	var id int64
	err := st.write(t.Context(), func(tx *sql.Tx) error {
		result, err := tx.ExecContext(t.Context(), `INSERT INTO messages (session_id, role, content, timestamp, active, compacted, message_uid)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, session, role, role+" text", now(), boolInt(active), boolInt(compacted), strs.Random(8))
		if err != nil {
			return err
		}
		id, err = result.LastInsertId()
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// publishRun executes a mutation publisher inside a store write transaction.
func publishRun(t *testing.T, st *store, run func(tx *sql.Tx) (applied, error)) (applied, error) {
	t.Helper()
	var out applied
	err := st.write(t.Context(), func(tx *sql.Tx) error {
		var err error
		out, err = run(tx)
		return err
	})
	return out, err
}

// textsAre asserts that each SQL query evaluates to the expected text value.
func textsAre(t *testing.T, st *store, want map[string]string, args ...any) {
	t.Helper()
	for query, value := range want {
		if got := fencedText(t, st, query, args...); got != value {
			t.Fatalf("%s %v = %q, want %q", query, args, got, value)
		}
	}
}

// Verify resetIn revokes unreserved unknown executions, leaves queued admissions pending, closes the
// parent with EndReset, routes to an owned child with reset metadata, and rejects busy or receiptless sessions.
func TestResetPublishesAFreshTarget(t *testing.T) {
	t.Parallel()
	st, epoch, id := picksSession(t)
	ctx := t.Context()
	fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
		VALUES ('turn:orphan', ?, 'compute', ?, 0, 'unknown', 'd')`, id, int64(epoch))
	fencedExec(t, st, `INSERT INTO admissions (admission_id, request_id, principal_id, session_id, lineage_json, payload_json, payload_digest,
		intent, status, created_at) VALUES ('a1', 'r1', 'uid:7', ?, '[]', '{}', 'd', 'queue', 'queued', 1)`, id)
	fencedExec(t, st, `UPDATE sessions SET model = 'model-z', pinned = 1, project_id = 'project-a' WHERE id = ?`, id)
	out, err := publishRun(t, st, func(tx *sql.Tx) (applied, error) { return st.resetIn(ctx, tx, id) })
	if err != nil {
		t.Fatalf("resetIn: %v", err)
	}
	child, _ := out.fields["target_session_id"].(string)
	if child == "" || child == id || !jsonx.Equal(out.fields, map[string]any{"target_session_id": child, "previous_target_session_id": id,
		"execution_generation": 1}) || len(out.revised) != 0 || !out.owning || !slices.Equal(out.touched, []string{id, child}) {
		t.Fatalf("reset result = %+v", out)
	}
	textsAre(t, st, map[string]string{
		`SELECT status FROM worker_executions WHERE execution_id = 'turn:orphan'`:                                    "terminal",
		`SELECT status FROM admissions WHERE admission_id = 'a1'`:                                                    "queued",
		`SELECT end_reason FROM sessions WHERE id = '` + id + `'`:                                                    sessions.EndReset,
		`SELECT runtime_generation FROM sessions WHERE id = '` + id + `'`:                                            "1",
		`SELECT runtime_revision FROM sessions WHERE id = '` + id + `'`:                                              "1",
		`SELECT parent_session_id FROM sessions WHERE id = '` + child + `'`:                                          id,
		`SELECT json_extract(model_config, '$._reset_from') FROM sessions WHERE id = '` + child + `'`:                id,
		`SELECT owner FROM sessions WHERE id = '` + child + `'`:                                                      st.self(),
		`SELECT surface FROM sessions WHERE id = '` + child + `'`:                                                    "tui",
		`SELECT model FROM sessions WHERE id = '` + child + `'`:                                                      "model-a",
		`SELECT pinned FROM sessions WHERE id = '` + child + `'`:                                                     "0",
		`SELECT COALESCE(project_id, 'none') FROM sessions WHERE id = '` + child + `'`:                               "none",
		`SELECT target_id FROM session_receipts WHERE session_id = '` + id + `'`:                                     child,
		`SELECT json_extract(entry_json, '$.session_id') FROM gateway_routing WHERE session_key = 'route:req-1'`:     child,
		`SELECT json_extract(entry_json, '$.is_fresh_reset') FROM gateway_routing WHERE session_key = 'route:req-1'`: "1",
		`SELECT json_extract(entry_json, '$.origin.chat_id') FROM gateway_routing WHERE session_key = 'route:req-1'`: id,
		`SELECT generation FROM conversation_generations WHERE source = 'tui' AND session_key = 'route:req-1'`:       "1",
	})
	facet := bindings{st}
	receipt, err := facet.Receipt(ctx, id)
	if err != nil || !slices.Equal(receipt.Lineage, []string{id, child}) {
		t.Fatalf("moved receipt = %+v, %v", receipt, err)
	}
	if tip, err := facet.ValidateLineage(ctx, receipt); err != nil || tip != child {
		t.Fatalf("ValidateLineage = %q, %v", tip, err)
	}
	if stamp, ok := receipt.Entry["created_at"].(string); !ok {
		t.Fatalf("reset entry missing created_at: %v", receipt.Entry)
	} else if _, err := authority.ParseISO(stamp); err != nil {
		t.Fatalf("ParseISO(%q) failed: %v", stamp, err)
	}

	fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
		VALUES ('w-run', ?, 'compute', ?, 1, 'running', 'd')`, child, int64(epoch))
	// A failed reset rolls back its prior orphan-worker cleanup along with the rest of the transaction.
	fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
		VALUES ('turn:orphan-2', ?, 'compute', ?, 1, 'unknown', 'd')`, id, int64(epoch))
	before := readCount(t, st, `SELECT COUNT(*) FROM sessions`)
	_, err = publishRun(t, st, func(tx *sql.Tx) (applied, error) { return st.resetIn(ctx, tx, id) })
	refusedWith(t, err, fault.ReasonSessionBusy, "reset with active target work")
	if after := readCount(t, st, `SELECT COUNT(*) FROM sessions`); after != before {
		t.Fatalf("refused reset left %d sessions, want %d", after, before)
	}
	if got := fencedText(t, st, `SELECT status FROM worker_executions WHERE execution_id = 'turn:orphan-2'`); got != "unknown" {
		t.Fatalf("refused reset modified orphan status to %s, want unknown", got)
	}
	fencedExec(t, st, `UPDATE worker_executions SET status = 'unknown' WHERE execution_id = 'w-run'`)
	fencedExec(t, st, `UPDATE worker_executions SET execution_id = 'admission-worker:a1' WHERE execution_id = 'w-run'`)
	_, err = publishRun(t, st, func(tx *sql.Tx) (applied, error) { return st.resetIn(ctx, tx, id) })
	refusedWith(t, err, fault.ReasonUnknownExecution, "reset with unknown admission worker outcome")
	if got := fencedText(t, st, `SELECT status FROM worker_executions WHERE execution_id = 'turn:orphan-2'`); got != "unknown" {
		t.Fatalf("unknown-execution reset modified orphan status to %s, want unknown", got)
	}
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('bare', 'default', 'tui', 'tui', 1)`)
	_, err = publishRun(t, st, func(tx *sql.Tx) (applied, error) { return st.resetIn(ctx, tx, "bare") })
	refusedWith(t, err, fault.ReasonCoordinationRequired, "reset on session without receipt")
}

// Verify resetIn revokes unreserved unknown worker executions across the entire runtime lineage
// (root, intermediate continuation, and routed target) while preserving admission-reserved workers and rolling back on refusal.
func TestResetDiscardsTheOrphansOfTheWholeRuntimeLineage(t *testing.T) {
	t.Parallel()
	st, epoch, id := picksSession(t)
	ctx := t.Context()
	reset := func() (applied, error) {
		return publishRun(t, st, func(tx *sql.Tx) (applied, error) { return st.resetIn(ctx, tx, id) })
	}
	first, err := reset()
	if err != nil {
		t.Fatalf("first reset: %v", err)
	}
	// Continuation after reset advances the receipt to the summarized session's child.
	summarized, _ := first.fields["target_session_id"].(string)
	continued, err := st.Continue(ctx, summarized, compressionRevision(t, st, summarized), &sessionsv1.Session{},
		[]*sessionsv1.Message{compressionSummary("so far")})
	if err != nil {
		t.Fatal(err)
	}
	target := continued.GetId()
	generation := authority.Generation(readCount(t, st, `SELECT runtime_generation FROM sessions WHERE id = ?`, id))
	if _, err := (executions{st}).Register(ctx, epoch, "standalone-worker", id, generation, workers.KindCompute, streamSecret, false); err != nil {
		t.Fatal(err)
	}
	restarted := begunEpoch(t, st, "restarted")
	later := admAdmit(t, ledger{st}, admInput(restarted, id, "later", "later"), true)
	_, _, err = ledger{st}.Claim(ctx, restarted, id, nil, authority.QueueHead{})
	refusedWith(t, err, fault.ReasonUnknownExecution, "claim blocked by unknown execution after takeover")
	worker := func(execution, session, status string) {
		t.Helper()
		fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
			VALUES (?, ?, 'compute', ?, 0, ?, 'd')`, execution, session, int64(epoch), status)
	}
	executionsAre := func(want map[string]string) {
		t.Helper()
		for execution, status := range want {
			if got := fencedText(t, st, `SELECT status FROM worker_executions WHERE execution_id = ?`, execution); got != status {
				t.Errorf("execution %s status = %s, want %s", execution, got, status)
			}
		}
	}
	worker("orphan-routed", target, "unknown")
	worker("running-logical", id, "running")
	before := readCount(t, st, `SELECT COUNT(*) FROM sessions`)
	_, err = reset()
	refusedWith(t, err, fault.ReasonSessionBusy, "reset with active work on root session")
	if after := readCount(t, st, `SELECT COUNT(*) FROM sessions`); after != before {
		t.Fatalf("refused reset left %d sessions, want %d", after, before)
	}
	executionsAre(map[string]string{"standalone-worker": "unknown", "orphan-routed": "unknown"})
	fencedExec(t, st, `UPDATE worker_executions SET status = 'terminal' WHERE execution_id = 'running-logical'`)
	worker("orphan-summarized", summarized, "unknown")
	worker(workers.AdmissionPrefix+later.ID, summarized, "unknown")
	out, err := reset()
	if err != nil {
		t.Fatalf("reset failed unexpectedly: %v", err)
	}
	child, _ := out.fields["target_session_id"].(string)
	if child == "" || child == target || out.fields["previous_target_session_id"] != target {
		t.Fatalf("reset = %+v, want new target after %s", out, target)
	}
	executionsAre(map[string]string{"standalone-worker": "terminal", "orphan-routed": "terminal", "orphan-summarized": "terminal",
		workers.AdmissionPrefix + later.ID: "unknown"})
	admClaim(t, ledger{st}, restarted, id, later.ID)
	_, err = (executions{st}).Adopt(ctx, restarted, "standalone-worker", id, generation, streamSecret)
	refusedWith(t, err, fault.ReasonStaleGeneration, "adopt revoked execution after reset")
}

// Verify branchIn copies active and prior compacted messages through the boundary, sets derived/user titles,
// inherits receipt policy picks, and enforces boundary, queue, and editor MCP preparation guards.
func TestBranchCopiesTheConversation(t *testing.T) {
	t.Parallel()
	st, _, id := picksSession(t)
	ctx := t.Context()
	folded := publishMessage(t, st, id, "user", false, true)
	publishMessage(t, st, id, "user", true, false)
	reply := publishMessage(t, st, id, "assistant", true, false)
	publishMessage(t, st, id, "tool", true, false)
	publishMessage(t, st, id, "user", true, false)
	pickReceipt(t, st, "k1", id, map[string]any{"session_id": id, "operation": "model", "revision": 0})
	branch := func(command authority.Branch, prepared *authority.PreparedMutation) (applied, error) {
		return publishRun(t, st, func(tx *sql.Tx) (applied, error) { return st.branchIn(ctx, tx, id, command, prepared) })
	}
	out, err := branch(authority.Branch{Through: reply}, nil)
	if err != nil {
		t.Fatalf("branchIn: %v", err)
	}
	child, _ := out.fields["branched_session_id"].(string)
	if child == "" || !jsonx.Equal(out.fields["copied_messages"], 3) || !slices.Equal(out.revised, []string{id}) ||
		!slices.Equal(out.touched, []string{id, child}) || out.owning {
		t.Fatalf("branchIn = %+v", out)
	}
	route := "agent:main:local:dm:" + child
	textsAre(t, st, map[string]string{
		`SELECT relation FROM sessions WHERE id = ?`:                                                                               sessions.RelationBranch,
		`SELECT parent_session_id FROM sessions WHERE id = ?`:                                                                      id,
		`SELECT conversation_id FROM sessions WHERE id = ?`:                                                                        child,
		`SELECT session_key FROM sessions WHERE id = ?`:                                                                            route,
		`SELECT chat_id FROM sessions WHERE id = ?`:                                                                                child,
		`SELECT user_id FROM sessions WHERE id = ?`:                                                                                "uid:7",
		`SELECT surface FROM sessions WHERE id = ?`:                                                                                "tui",
		`SELECT model FROM sessions WHERE id = ?`:                                                                                  "model-a",
		`SELECT cwd FROM sessions WHERE id = ?`:                                                                                    "/work",
		`SELECT title FROM sessions WHERE id = ?`:                                                                                  "branch",
		`SELECT title_source FROM sessions WHERE id = ?`:                                                                           sessions.TitleDerived,
		`SELECT message_count FROM sessions WHERE id = ?`:                                                                          "3",
		`SELECT fork_after_row_id = (SELECT MAX(id) FROM messages WHERE session_id = ?1) FROM sessions WHERE id = ?1`:              "1",
		`SELECT COUNT(*) FROM messages WHERE session_id = ? AND active = 0 AND compacted = 1`:                                      "1",
		`SELECT COUNT(*) FROM messages WHERE session_id = ? AND platform_message_id IS NOT NULL`:                                   "0",
		`SELECT picks_json FROM session_receipts WHERE session_id = ?`:                                                             `["model"]`,
		`SELECT target_id FROM session_receipts WHERE session_id = ?`:                                                              child,
		`SELECT json_extract(entry_json, '$.origin.chat_id') FROM gateway_routing WHERE session_key = 'agent:main:local:dm:' || ?`: child,
	}, child)
	receipt, err := bindings{st}.Receipt(ctx, child)
	if err != nil || !strings.HasPrefix(receipt.Request, "branch:") || child != authority.LocalID("default", "uid:7", receipt.Request) ||
		receipt.Route != route || receipt.Target() != child {
		t.Fatalf("branch receipt = %+v, %v", receipt, err)
	}
	if tip, err := (bindings{st}).ValidateLineage(ctx, receipt); err != nil || tip != child {
		t.Fatalf("branch ValidateLineage = %q, %v", tip, err)
	}
	if picks, err := st.PolicyPicks(ctx, child); err != nil || !maps.Equal(picks, map[string]bool{"model": true}) {
		t.Fatalf("branch picks = %v, %v", picks, err)
	}

	out, err = branch(authority.Branch{}, nil)
	if err != nil || !jsonx.Equal(out.fields["copied_messages"], 4) {
		t.Fatalf("full branch = %+v, %v", out, err)
	}
	if got := fencedText(t, st, `SELECT title FROM sessions WHERE id = ?`, out.fields["branched_session_id"]); got != "branch #2" {
		t.Fatalf("second branch title = %q, want branch #2", got)
	}
	named := "Mine"
	if out, err = branch(authority.Branch{Title: &named}, nil); err != nil {
		t.Fatalf("named branch: %v", err)
	}
	textsAre(t, st, map[string]string{`SELECT title FROM sessions WHERE id = ?`: "Mine", `SELECT title_source FROM sessions WHERE id = ?`: sessions.TitleUser},
		out.fields["branched_session_id"])
	_, err = branch(authority.Branch{Through: folded}, nil)
	refusedWith(t, err, fault.ReasonInvalidParams, "inactive boundary message")

	fencedExec(t, st, `UPDATE session_receipts SET policy_json = json_set(policy_json, '$.editor_mcp_json', 'sel', '$.edit_approval_policy', 'session')
		WHERE session_id = ?`, id)
	_, err = branch(authority.Branch{}, nil)
	refusedWith(t, err, fault.ReasonCoordinationRequired, "editor MCP servers without prepared commit")
	prepared := &authority.PreparedMutation{Request: "req-b", Child: "someone-else", ParentEditorMCP: "sel", EditorMCP: "child-sel",
		Toolsets: []string{"files"}}
	_, err = branch(authority.Branch{}, prepared)
	refusedWith(t, err, fault.ReasonRevisionConflict, "prepared child mismatch")
	prepared.Child = authority.LocalID("default", "uid:7", "req-b")
	prepared.ParentEditorMCP = "other"
	_, err = branch(authority.Branch{}, prepared)
	refusedWith(t, err, fault.ReasonRevisionConflict, "prepared parent editor MCP mismatch")
	prepared.ParentEditorMCP = "sel"
	if out, err = branch(authority.Branch{}, prepared); err != nil || out.fields["branched_session_id"] != prepared.Child {
		t.Fatalf("prepared branch = %+v, %v", out, err)
	}
	textsAre(t, st, map[string]string{
		`SELECT json_extract(policy_json, '$.editor_mcp_json') FROM session_receipts WHERE session_id = ?`:      "child-sel",
		`SELECT json_extract(policy_json, '$.edit_approval_policy') FROM session_receipts WHERE session_id = ?`: authority.EditAsk,
		`SELECT json_extract(policy_json, '$.toolsets[0]') FROM session_receipts WHERE session_id = ?`:          "files",
		`SELECT json_type(policy_json, '$.config_secret_ref') FROM session_receipts WHERE session_id = ?`:       "null",
		`SELECT request_id FROM session_receipts WHERE session_id = ?`:                                          "req-b",
	}, prepared.Child)
	_, err = branch(authority.Branch{}, prepared)
	var taken *fault.Conflict
	if !errors.As(err, &taken) {
		t.Fatalf("duplicate prepared branch error = %v, want *fault.Conflict", err)
	}
	fencedExec(t, st, `INSERT INTO admissions (admission_id, request_id, principal_id, session_id, lineage_json, payload_json, payload_digest,
		intent, status, created_at) VALUES ('a1', 'r1', 'uid:7', ?, '[]', '{}', 'd', 'queue', 'queued', 1)`, id)
	_, err = branch(authority.Branch{}, nil)
	refusedWith(t, err, fault.ReasonSessionBusy, "branch with queued admission")
}

// Verify compressIn commits in-place compactions or creates owned continuation targets using frozen settings,
// advances execution generation without mutating caller messages, and rejects missing/stale/empty requests.
func TestCompressCommitsThePreparedSummary(t *testing.T) {
	t.Parallel()
	st, _, id := picksSession(t)
	ctx := t.Context()
	if err := st.Own(ctx, id); err != nil {
		t.Fatal(err)
	}
	publishMessage(t, st, id, "user", true, false)
	publishMessage(t, st, id, "assistant", true, false)
	compress := func(prepared *authority.PreparedMutation) (applied, error) {
		return publishRun(t, st, func(tx *sql.Tx) (applied, error) { return st.compressIn(ctx, tx, id, prepared) })
	}
	_, err := compress(nil)
	refusedWith(t, err, fault.ReasonCoordinationRequired, "compress without prepared mutation")
	summary := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "so far", Summary: true}
	prepared := &authority.PreparedMutation{Snapshot: snapshotIn(t, st, id), InPlace: true, Messages: []*sessionsv1.Message{summary},
		Summary: "so far"}
	out, err := compress(prepared)
	if err != nil || !jsonx.Equal(out.fields, map[string]any{"target_session_id": id, "previous_target_session_id": id,
		"execution_generation": 1, "message_count": 1, "summary": "so far"}) || !slices.Equal(out.revised, []string{id}) || out.owning {
		t.Fatalf("in-place compress = %+v, %v", out, err)
	}
	if summary.GetId() != 0 || summary.GetUid() != "" {
		t.Fatalf("caller message mutated: %v", summary)
	}
	textsAre(t, st, map[string]string{
		`SELECT COUNT(*) FROM messages WHERE session_id = ? AND active = 1`:                   "1",
		`SELECT COUNT(*) FROM messages WHERE session_id = ? AND active = 1 AND summary = 1`:   "1",
		`SELECT COUNT(*) FROM messages WHERE session_id = ? AND active = 0 AND compacted = 1`: "2",
		`SELECT runtime_generation FROM sessions WHERE id = ?`:                                "1",
	}, id)
	fencedExec(t, st, `UPDATE sessions SET runtime_revision = runtime_revision + 1 WHERE id = ?`, id)
	_, err = compress(prepared)
	refusedWith(t, err, fault.ReasonRevisionConflict, "compress after snapshot revision advance")

	revision := fencedText(t, st, `SELECT runtime_revision FROM sessions WHERE id = ?`, id)
	empty := &authority.PreparedMutation{Snapshot: snapshotIn(t, st, id)}
	before := readCount(t, st, `SELECT COUNT(*) FROM sessions`)
	if _, err := compress(empty); err == nil {
		t.Fatal("empty continuation succeeded unexpectedly")
	}
	if after := readCount(t, st, `SELECT COUNT(*) FROM sessions`); after != before {
		t.Fatalf("refused continuation left %d sessions, want %d", after, before)
	}
	// Continuation uses the model from frozen receipt settings even if the target session model changed.
	fencedExec(t, st, `UPDATE sessions SET model = 'model-z' WHERE id = ?`, id)
	rotation := &authority.PreparedMutation{Snapshot: snapshotIn(t, st, id), Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER,
		Text: "summary two", Summary: true}}}
	out, err = compress(rotation)
	if err != nil {
		t.Fatalf("continuation compress: %v", err)
	}
	child, _ := out.fields["target_session_id"].(string)
	if child == "" || child == id || !jsonx.Equal(out.fields, map[string]any{"target_session_id": child, "previous_target_session_id": id,
		"execution_generation": 2, "message_count": 1, "summary": nil}) || len(out.revised) != 0 || !out.owning {
		t.Fatalf("continuation compress = %+v", out)
	}
	textsAre(t, st, map[string]string{
		`SELECT end_reason FROM sessions WHERE id = ?1`:                                                          sessions.EndCompression,
		`SELECT runtime_revision - ` + revision + ` FROM sessions WHERE id = ?1`:                                 "1",
		`SELECT relation FROM sessions WHERE id = ?2`:                                                            sessions.RelationContinuation,
		`SELECT parent_session_id FROM sessions WHERE id = ?2`:                                                   id,
		`SELECT owner FROM sessions WHERE id = ?2`:                                                               st.self(),
		`SELECT surface FROM sessions WHERE id = ?2`:                                                             "tui",
		`SELECT model FROM sessions WHERE id = ?2`:                                                               "model-a",
		`SELECT cwd FROM sessions WHERE id = ?2`:                                                                 "/work",
		`SELECT target_id FROM session_receipts WHERE session_id = ?1`:                                           child,
		`SELECT json_extract(entry_json, '$.session_id') FROM gateway_routing WHERE session_key = 'route:req-1'`: child,
	}, id, child)
	receipt, err := bindings{st}.Receipt(ctx, id)
	if err != nil || !slices.Equal(receipt.Lineage, []string{id, child}) {
		t.Fatalf("receipt after continuation = %+v, %v", receipt, err)
	}
	if snapshot := snapshotIn(t, st, id); snapshot.Target != child {
		t.Fatalf("snapshot target = %s, want %s", snapshot.Target, child)
	}
}

// Verify profileOfKey extracts profile names across agent namespaces and pyISO formats local ISO timestamps accurately.
func TestProfileOfKeyAndStamps(t *testing.T) {
	t.Parallel()
	for route, want := range map[string]string{
		"agent:main:local:dm:x": "default", "agent::local:dm:x": "default", "agent:main~:local:dm:x": "main", "agent:work:local:dm:x": "work",
		"route:req-1": "default", "": "default", "agent": "default", "agent:default:q": "default", "foo:bar": "default",
	} {
		if got := profileOfKey(route); got != want {
			t.Fatalf("profileOfKey(%q) = %q, want %q", route, got, want)
		}
	}
	for _, namespace := range []string{"agent:main:", "agent:main~:", "agent:work:"} {
		if got := sessions.ChatKey(profileOfKey(namespace+"local:dm:x"), "local", "dm", "c"); got != namespace+"local:dm:c" {
			t.Fatalf("branch route under %s = %q", namespace, got)
		}
	}
	at := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.Local)
	if got := pyISO(at); got != "2026-01-02T03:04:05" {
		t.Fatalf("pyISO(whole second) = %q", got)
	}
	at = at.Add(1500*time.Microsecond + 700*time.Nanosecond)
	if got := pyISO(at); got != "2026-01-02T03:04:05.001500" {
		t.Fatalf("pyISO(with microseconds) = %q", got)
	}
	read, err := authority.ParseISO(pyISO(at))
	if err != nil || !read.Equal(at.Truncate(time.Microsecond)) {
		t.Fatalf("ParseISO(pyISO) = %v, %v, want %v", read, err, at.Truncate(time.Microsecond))
	}
}

// Verify branch, compress, and policy commands require a local receipt before executing.
func TestPublishNeedsALocalReceipt(t *testing.T) {
	t.Parallel()
	st, _, _ := picksSession(t)
	ctx := t.Context()
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('bare', 'default', 'tui', 'tui', 1)`)
	_, err := publishRun(t, st, func(tx *sql.Tx) (applied, error) { return st.branchIn(ctx, tx, "bare", authority.Branch{}, nil) })
	refusedWith(t, err, fault.ReasonCoordinationRequired, "branch without receipt")
	_, err = publishRun(t, st, func(tx *sql.Tx) (applied, error) {
		return st.compressIn(ctx, tx, "bare", &authority.PreparedMutation{InPlace: true})
	})
	refusedWith(t, err, fault.ReasonCoordinationRequired, "compress without receipt")
	_, err = policyRun(t, st, "bare", authority.EditPolicy{Policy: authority.EditAsk}, &authority.PreparedMutation{Policy: map[string]any{}})
	refusedWith(t, err, fault.ReasonCoordinationRequired, "policy command without receipt")
	if n := readCount(t, st, `SELECT COUNT(*) FROM sessions`); n != 2 {
		t.Fatalf("refused commands left %d sessions, want 2", n)
	}
}

// Verify branch titles derive from parent titles, branch origins inherit parent profile, and empty parent editor MCP config works cleanly.
func TestBranchKeepsTheParentsNamesAndServers(t *testing.T) {
	t.Parallel()
	st, _, id := picksSession(t)
	ctx := t.Context()
	fencedExec(t, st, `UPDATE sessions SET title = 'Auth refactor', title_source = ? WHERE id = ?`, sessions.TitleUser, id)
	fencedExec(t, st, `UPDATE session_receipts SET entry_json = json_set(entry_json, '$.origin.profile', 'work'),
		policy_json = json_set(policy_json, '$.editor_mcp_json', '') WHERE session_id = ?`, id)
	branch := func(prepared *authority.PreparedMutation) string {
		t.Helper()
		out, err := publishRun(t, st, func(tx *sql.Tx) (applied, error) { return st.branchIn(ctx, tx, id, authority.Branch{}, prepared) })
		if err != nil {
			t.Fatalf("branchIn: %v", err)
		}
		child, _ := out.fields["branched_session_id"].(string)
		return child
	}
	child := branch(nil)
	textsAre(t, st, map[string]string{
		`SELECT title FROM sessions WHERE id = ?`:                                                                                  "Auth refactor #2",
		`SELECT title_source FROM sessions WHERE id = ?`:                                                                           sessions.TitleDerived,
		`SELECT json_extract(origin_json, '$.profile') FROM sessions WHERE id = ?`:                                                 "work",
		`SELECT json_extract(entry_json, '$.origin.profile') FROM session_receipts WHERE session_id = ?`:                           "work",
		`SELECT json_extract(entry_json, '$.origin.profile') FROM gateway_routing WHERE session_key = 'agent:main:local:dm:' || ?`: "work",
	}, child)
	prepared := &authority.PreparedMutation{Request: "req-b", Child: authority.LocalID("default", "uid:7", "req-b"), EditorMCP: "child-sel",
		Toolsets: []string{"files"}}
	if got := branch(prepared); got != prepared.Child {
		t.Fatalf("branch against empty selection created %s, want %s", got, prepared.Child)
	}
	textsAre(t, st, map[string]string{
		`SELECT title FROM sessions WHERE id = ?`:                                                          "Auth refactor #3",
		`SELECT json_extract(policy_json, '$.editor_mcp_json') FROM session_receipts WHERE session_id = ?`: "child-sel",
		`SELECT json_extract(policy_json, '$.toolsets[0]') FROM session_receipts WHERE session_id = ?`:     "files",
	}, prepared.Child)
}
