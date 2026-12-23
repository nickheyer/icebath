package sessions

import (
	"database/sql"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

func bindingEntry(session string) map[string]any {
	return map[string]any{"session_id": session, "created_at": "2026-01-02T03:04:05+00:00", "updated_at": "2026-01-02T03:04:05+00:00",
		"origin": map[string]any{"chat_id": session, "user_id": "uid:7"}}
}

func localBinding(request string) authority.NewBinding {
	principal := authority.Principal("uid:7")
	session := authority.LocalID("default", principal, request)
	return authority.NewBinding{Profile: "default", Principal: principal, Request: request, Session: session, Route: "route:" + request,
		Entry: bindingEntry(session), Policy: map[string]any{"source": "tui", "request_json": `{"model":"model-a"}`, "model": "model-a",
			"cwd": "/work"}}
}

func reservedLocal(t *testing.T, st *store, epoch authority.Epoch, binding authority.NewBinding) authority.Binding {
	t.Helper()
	reserved, err := bindings{st}.Reserve(t.Context(), epoch, binding, nil, nil)
	if err != nil || !reserved.Created {
		t.Fatalf("Reserve(%s) = %+v, %v", binding.Session, reserved, err)
	}
	return reserved.Binding
}

func adoptedBinding(id string) authority.NewBinding {
	binding := localBinding("req-" + id)
	binding.Session, binding.Adopted, binding.Lineage = id, id, []string{id}
	binding.Entry = bindingEntry(id)
	return binding
}

// localDump serializes every non-virtual SQLite table deterministically for before/after rollback comparisons.
func localDump(t *testing.T, st *store) string {
	t.Helper()
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	tables := firstColumn(t, db, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite\_stat%' ESCAPE '\'
		AND sql NOT LIKE 'CREATE VIRTUAL TABLE%' ORDER BY name`)
	var out strings.Builder
	for _, table := range tables {
		rows, err := db.QueryContext(t.Context(), `SELECT * FROM "`+table+`"`)
		if err != nil {
			t.Fatalf("reading %s: %v", table, err)
		}
		columns, err := rows.Columns()
		if err != nil {
			rows.Close()
			t.Fatalf("reading %s: %v", table, err)
		}
		var lines []string
		for rows.Next() {
			values := make([]any, len(columns))
			into := make([]any, len(columns))
			for i := range values {
				into[i] = &values[i]
			}
			if err := rows.Scan(into...); err != nil {
				rows.Close()
				t.Fatalf("reading %s: %v", table, err)
			}
			lines = append(lines, fmt.Sprintf("%#v", values))
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			t.Fatalf("reading %s: %v", table, err)
		}
		slices.Sort(lines)
		fmt.Fprintf(&out, "%s %v\n%s\n", table, columns, strings.Join(lines, "\n"))
	}
	return out.String()
}

// localRolledBack verifies call rolls back completely on a failing trigger on event, then succeeds in one write once dropped.
func localRolledBack(t *testing.T, st *store, what, event string, call func() error) {
	t.Helper()
	fencedExec(t, st, `CREATE TRIGGER local_refused `+event+` BEGIN SELECT RAISE(ABORT, 'test write abort'); END`)
	before := localDump(t, st)
	if err := call(); err == nil {
		t.Fatalf("%s succeeded despite abort trigger on %s", what, event)
	}
	if localDump(t, st) != before {
		t.Fatalf("%s left partial changes after abort trigger on %s", what, event)
	}
	fencedExec(t, st, `DROP TRIGGER local_refused`)
	writes := st.writes.Load()
	if err := call(); err != nil {
		t.Fatalf("%s after removing trigger: %v", what, err)
	}
	if n := st.writes.Load() - writes; n != 1 {
		t.Fatalf("%s performed %d writes, want 1", what, n)
	}
	if localDump(t, st) == before {
		t.Fatalf("%s made zero database changes", what)
	}
}

func TestReserveReplaysAnExactRetryAndRefusesTheRest(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	binding := localBinding("req-1")
	receipt := reservedLocal(t, st, epoch, binding)
	for query, want := range map[string]string{
		`SELECT surface FROM sessions WHERE id = ?`:                                                              "tui",
		`SELECT session_key FROM sessions WHERE id = ?`:                                                          binding.Route,
		`SELECT chat_id FROM sessions WHERE id = ?`:                                                              binding.Session,
		`SELECT user_id FROM sessions WHERE id = ?`:                                                              "uid:7",
		`SELECT cwd FROM sessions WHERE id = ?`:                                                                  "/work",
		`SELECT model FROM sessions WHERE id = ?`:                                                                "model-a",
		`SELECT target_id FROM session_receipts WHERE session_id = ?`:                                            binding.Session,
		`SELECT json_extract(entry_json, '$.session_id') FROM gateway_routing WHERE session_key = 'route:req-1'`: binding.Session,
	} {
		args := []any{binding.Session}
		if !strings.Contains(query, "?") {
			args = nil
		}
		if got := fencedText(t, st, query, args...); got != want {
			t.Fatalf("%s = %q, want %q", query, got, want)
		}
	}
	stored, err := facet.Receipt(t.Context(), binding.Session)
	if err != nil || !sameReceipt(stored, receipt) || !slices.Equal(stored.Lineage, []string{binding.Session}) {
		t.Fatalf("Receipt = %+v, %v, want %+v", stored, err, receipt)
	}
	replay, err := facet.Reserve(t.Context(), epoch, binding, nil, nil)
	if err != nil || replay.Created || !sameReceipt(replay.Binding, receipt) {
		t.Fatalf("exact retry Reserve = %+v, %v", replay, err)
	}
	_, err = facet.Reserve(t.Context(), epoch+100, binding, nil, nil)
	staleEpoch(t, err, "stale epoch before replay")
	moved := localBinding("req-1")
	moved.Route = "route:elsewhere"
	_, err = facet.Reserve(t.Context(), epoch, moved, nil, nil)
	refusedWith(t, err, fault.ReasonInvalidParams, "retry with different route")
	asked := localBinding("req-1")
	asked.Policy["request_json"] = `{"model":"model-b"}`
	_, err = facet.Reserve(t.Context(), epoch, asked, nil, nil)
	refusedWith(t, err, fault.ReasonInvalidParams, "retry with different request")
	held := localBinding("req-2")
	held.Route = binding.Route
	_, err = facet.Reserve(t.Context(), epoch, held, nil, nil)
	refusedWith(t, err, fault.ReasonAdmissionConflict, "occupied route")
	gone := localBinding("req-3")
	fencedExec(t, st, `INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES (?, ?, 0)`, gone.Session, now())
	_, err = facet.Reserve(t.Context(), epoch, gone, nil, nil)
	refusedWith(t, err, fault.ReasonNotFound, "retired session ID")
	bare := localBinding("req-4")
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES (?, 'default', 'tui', 'tui', 1)`, bare.Session)
	_, err = facet.Reserve(t.Context(), epoch, bare, nil, nil)
	refusedWith(t, err, fault.ReasonStorageUnavailable, "existing session row without receipt")
	frozen := localBinding("req-5")
	frozen.Policy["client_env_json"] = `{}`
	_, err = facet.Reserve(t.Context(), epoch, frozen, nil, nil)
	refusedWith(t, err, fault.ReasonInvalidParams, "frozen client_env_json without request client_env")
	if n := readCount(t, st, `SELECT COUNT(*) FROM session_receipts`); n != 1 {
		t.Fatalf("refused reservations created unexpected receipts: count=%d, want 1", n)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE id IN (?, ?, ?)`, held.Session, gone.Session, frozen.Session); n != 0 {
		t.Fatalf("refused reservations created %d session rows", n)
	}
	if ids, err := facet.LocalIDs(t.Context()); err != nil || !slices.Equal(ids, []string{binding.Session}) {
		t.Fatalf("LocalIDs = %v, %v", ids, err)
	}
}

// TestReserveStoresTheRowTheRouteAndTheReceiptWhole verifies atomic persistence, source/cwd/project defaults, and cross-opener replay
// (upstream test_reserve_publishes_session_route_and_receipt_together, test_a_source_that_is_no_surface_stores_no_created_source,
// test_row_cwd_follows_the_create_request, test_reservation_survives_reopen_and_replays, test_bindings_and_epochs_are_scope_isolated).
func TestReserveStoresTheRowTheRouteAndTheReceiptWhole(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	st, _ := openTestStore(t, dir)
	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	binding := localBinding("req-atomic")
	binding.CreatedSource = "cli"
	binding.Entry["display_name"] = "Caller"
	binding.Entry["input_tokens"] = 3
	binding.Entry["was_auto_reset"] = false
	made, err := facet.Reserve(ctx, epoch, binding, nil, nil)
	if err != nil || !made.Created {
		t.Fatalf("Reserve = %+v, %v", made, err)
	}
	stored := made.Binding
	if stored.Session != binding.Session || stored.Route != binding.Route || stored.Principal != binding.Principal ||
		stored.Request != binding.Request || stored.Profile != binding.Profile || stored.Target() != binding.Session || stored.Adopted != "" ||
		!slices.Equal(stored.Lineage, []string{binding.Session}) || !jsonx.Equal(stored.Entry, binding.Entry) ||
		!jsonx.Equal(stored.Policy, binding.Policy) {
		t.Fatalf("reserved receipt = %+v", stored)
	}
	origin, err := authority.StoredObject(binding.Entry["origin"])
	if err != nil {
		t.Fatal(err)
	}
	for query, want := range map[string]string{
		`SELECT source FROM sessions WHERE id = ?`:          "cli",
		`SELECT surface FROM sessions WHERE id = ?`:         "tui",
		`SELECT profile FROM sessions WHERE id = ?`:         "default",
		`SELECT chat_type FROM sessions WHERE id = ?`:       "dm",
		`SELECT created_by FROM sessions WHERE id = ?`:      st.self(),
		`SELECT conversation_id FROM sessions WHERE id = ?`: binding.Session,
		`SELECT origin_json FROM sessions WHERE id = ?`:     origin,
	} {
		if got := fencedText(t, st, query, binding.Session); got != want {
			t.Fatalf("%s = %q, want %q", query, got, want)
		}
	}
	created, err := authority.ParseISO("2026-01-02T03:04:05+00:00")
	if err != nil {
		t.Fatal(err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM sessions s JOIN gateway_routing g ON g.session_key = s.session_key
		WHERE s.id = ? AND s.started_at = ? AND g.updated_at = ?`, binding.Session, seconds(created), seconds(created)); n != 1 {
		t.Fatal("session started_at and route updated_at did not match entry created_at")
	}
	routed, err := jsonx.DecodeLoose([]byte(fencedText(t, st, `SELECT entry_json FROM gateway_routing WHERE scope = '' AND session_key = ?`,
		binding.Route)))
	if err != nil || !jsonx.Equal(routed, binding.Entry) {
		t.Fatalf("gateway_routing entry = %v, %v, want %v", routed, err, binding.Entry)
	}
	if read, err := facet.Receipt(ctx, binding.Session); err != nil || !sameReceipt(read, stored) {
		t.Fatalf("Receipt = %+v, %v", read, err)
	}
	other, _ := openTestStore(t, dir)
	if read, err := (bindings{other}).Receipt(ctx, binding.Session); err != nil || !sameReceipt(read, stored) {
		t.Fatalf("Receipt across reopen = %+v, %v", read, err)
	}
	theirs := begunEpoch(t, other, "other")
	if again, err := (bindings{other}).Reserve(ctx, theirs, binding, nil, nil); err != nil || again.Created || !sameReceipt(again.Binding, stored) {
		t.Fatalf("replay across reopen = %+v, %v", again, err)
	}

	for n, c := range []struct{ policy, created, source string }{{"local", "", "local"}, {"local", "cli", "cli"}, {"tui", "", "tui"}} {
		labelled := localBinding(fmt.Sprintf("req-source-%d", n))
		labelled.Policy["source"], labelled.CreatedSource = c.policy, c.created
		reservedLocal(t, st, epoch, labelled)
		if got := fencedText(t, st, `SELECT source || '|' || surface FROM sessions WHERE id = ?`, labelled.Session); got != c.source+"|"+c.policy {
			t.Errorf("policy=%q created=%q stored %q, want %q", c.policy, c.created, got, c.source+"|"+c.policy)
		}
	}
	for n, c := range []struct{ request, want string }{
		{`{"row_cwd":"/rows","project_id":"p-1"}`, "/rows|p-1"},
		{`{"row_cwd":"","project_id":"  "}`, "unset|unset"},
		{`{"row_cwd":7,"project_id":5}`, "/work|unset"},
		{`[1]`, "/work|unset"},
	} {
		filed := localBinding(fmt.Sprintf("req-cwd-%d", n))
		filed.Policy["request_json"] = c.request
		reservedLocal(t, st, epoch, filed)
		if got := fencedText(t, st, `SELECT COALESCE(cwd, 'unset') || '|' || COALESCE(project_id, 'unset') FROM sessions WHERE id = ?`,
			filed.Session); got != c.want {
			t.Errorf("request %s stored cwd|project %q, want %q", c.request, got, c.want)
		}
	}
}

// TestReserveJudgesARetryByItsIdentityAndItsFrozenRequest checks epoch fencing, JSON validation, retry equivalence, client env rules,
// and corrupt receipt errors (upstream test_reserve_is_fenced_fail_closed_on_epoch, test_epoch_precedes_replay,
// test_unencodable_payload_is_invalid_params_even_with_a_stale_epoch, test_identity_or_request_mismatch_under_the_same_id_is_invalid_params,
// test_retry_matches_the_request_as_the_client_sent_it, test_client_env_retry_is_judged_by_the_frozen_rules,
// test_corrupt_stored_receipt_is_storage_unavailable, test_receipt_is_storage_unavailable_without_a_receipt).
func TestReserveJudgesARetryByItsIdentityAndItsFrozenRequest(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	facet := bindings{st}
	earlier := begunEpoch(t, st, "local")
	epoch := begunEpoch(t, st, "local again")
	for _, stale := range []authority.Epoch{0, earlier, epoch + 100} {
		_, err := facet.Reserve(ctx, stale, localBinding("req-1"), nil, nil)
		staleEpoch(t, err, "Reserve under epoch "+stale.String())
	}
	_, err := facet.Receipt(ctx, localBinding("req-1").Session)
	refusedWith(t, err, fault.ReasonStorageUnavailable, "Receipt after fenced Reserve")
	poisoned := localBinding("req-nan")
	poisoned.Policy["budget"] = math.NaN()
	_, err = facet.Reserve(ctx, 0, poisoned, nil, nil)
	refusedWith(t, err, fault.ReasonInvalidParams, "NaN policy value under stale epoch")

	first := localBinding("req-1")
	first.Policy["request_json"] = `{"kind":"launch","n":1}`
	receipt := reservedLocal(t, st, epoch, first)
	for what, change := range map[string]func(*authority.NewBinding){
		"different route":      func(b *authority.NewBinding) { b.Route = "route:other" },
		"different sender":     func(b *authority.NewBinding) { b.Principal = "uid:8" },
		"different request id": func(b *authority.NewBinding) { b.Request = "req-2" },
		"different profile":    func(b *authority.NewBinding) { b.Profile = "work" },
		"different request":    func(b *authority.NewBinding) { b.Policy["request_json"] = `{"kind":"launch","n":2}` },
	} {
		changed := localBinding("req-1")
		changed.Policy["request_json"] = first.Policy["request_json"]
		change(&changed)
		_, err := facet.Reserve(ctx, epoch, changed, nil, nil)
		refusedWith(t, err, fault.ReasonInvalidParams, "retry with "+what)
	}
	if stored, err := facet.Receipt(ctx, first.Session); err != nil || !sameReceipt(stored, receipt) {
		t.Fatalf("stored receipt modified: %+v, %v", stored, err)
	}

	sent := localBinding("req-sent")
	sent.Policy["request_json"] = `{"model":"model-a","model_requested":"alias-a","base_url":"https://a.example","desktop_local":true}`
	saved := reservedLocal(t, st, epoch, sent)
	retry := localBinding("req-sent")
	retry.Policy["request_json"] = `{"model":"model-b","model_requested":"alias-a","base_url":"https://b.example"}`
	if again, err := facet.Reserve(ctx, epoch, retry, nil, nil); err != nil || again.Created || !sameReceipt(again.Binding, saved) {
		t.Fatalf("matching client request retry = %+v, %v, want replay", again, err)
	}

	frozen := localBinding("req-env")
	frozen.Policy["client_env_json"] = `{"PATH":"/bin"}`
	frozen.Policy["client_env_rules_json"] = `{"behaviour":[],"names":["PATH"],"prefixes":[],"secret":["TOKEN"]}`
	_, err = facet.Reserve(ctx, 0, frozen, nil, nil)
	refusedWith(t, err, fault.ReasonInvalidParams, "frozen client_env_json without request client_env")
	if made, err := facet.Reserve(ctx, epoch, frozen, map[string]any{"client_env": map[string]any{"PATH": "/bin"}}, nil); err != nil ||
		!made.Created {
		t.Fatalf("Reserve with matching client_env = %+v, %v", made, err)
	}
	kept := map[string]any{"client_env": map[string]any{"PATH": "/bin", "API_TOKEN": "dropped", "OTHER": "dropped"}}
	if again, err := facet.Reserve(ctx, epoch, frozen, kept, nil); err != nil || again.Created {
		t.Fatalf("retry with ignored extra client_env vars = %+v, %v, want replay", again, err)
	}
	for what, request := range map[string]map[string]any{
		"changed value":         {"client_env": map[string]any{"PATH": "/usr/bin"}},
		"missing client_env":    {},
		"non-object client_env": {"client_env": []any{"PATH"}},
	} {
		_, err := facet.Reserve(ctx, epoch, frozen, request, nil)
		refusedWith(t, err, fault.ReasonInvalidParams, "retry with "+what)
	}

	for n, column := range []string{"entry_json", "policy_json"} {
		corrupt := localBinding(fmt.Sprintf("req-corrupt-%d", n))
		reservedLocal(t, st, epoch, corrupt)
		fencedExec(t, st, `UPDATE session_receipts SET `+column+` = ? WHERE session_id = ?`, []string{"{not json", "[1, 2]"}[n], corrupt.Session)
		_, err := facet.Receipt(ctx, corrupt.Session)
		refusedWith(t, err, fault.ReasonStorageUnavailable, "Receipt with invalid "+column)
		_, err = facet.Reserve(ctx, epoch, corrupt, nil, nil)
		refusedWith(t, err, fault.ReasonStorageUnavailable, "Reserve replay with invalid "+column)
	}
	_, err = facet.Receipt(ctx, "local-absent")
	refusedWith(t, err, fault.ReasonStorageUnavailable, "missing session Receipt")
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('plain-row', 'default', 'tui', 'tui', 1)`)
	_, err = facet.Receipt(ctx, "plain-row")
	refusedWith(t, err, fault.ReasonStorageUnavailable, "unreceipted session Receipt")
}

func TestResetTargetMovesTheReceipt(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	binding := localBinding("req-1")
	reservedLocal(t, st, epoch, binding)
	owner, child := binding.Session, "local-child-1"
	if err := facet.ResetTarget(t.Context(), epoch, owner, bindingEntry(child)); err != nil {
		t.Fatalf("ResetTarget: %v", err)
	}
	for query, want := range map[string]string{
		`SELECT parent_session_id FROM sessions WHERE id = '` + child + `'`:                                      owner,
		`SELECT json_extract(model_config, '$._reset_from') FROM sessions WHERE id = '` + child + `'`:            owner,
		`SELECT session_key FROM sessions WHERE id = '` + child + `'`:                                            binding.Route,
		`SELECT end_reason FROM sessions WHERE id = '` + owner + `'`:                                             sessions.EndReset,
		`SELECT runtime_generation FROM sessions WHERE id = '` + owner + `'`:                                     "1",
		`SELECT runtime_revision FROM sessions WHERE id = '` + owner + `'`:                                       "1",
		`SELECT target_id FROM session_receipts WHERE session_id = '` + owner + `'`:                              child,
		`SELECT json_extract(entry_json, '$.session_id') FROM gateway_routing WHERE session_key = 'route:req-1'`: child,
		`SELECT generation FROM conversation_generations WHERE source = 'tui' AND session_key = 'route:req-1'`:   "1",
	} {
		if got := fencedText(t, st, query); got != want {
			t.Fatalf("%s = %q, want %q", query, got, want)
		}
	}
	stored, err := facet.Receipt(t.Context(), owner)
	if err != nil || !slices.Equal(stored.Lineage, []string{owner, child}) || stored.Target() != child {
		t.Fatalf("updated receipt = %+v, %v", stored, err)
	}
	if tip, err := facet.ValidateLineage(t.Context(), stored); err != nil || tip != child {
		t.Fatalf("ValidateLineage = %q, %v", tip, err)
	}
	if ids, err := facet.ConversationIDs(t.Context(), child); err != nil || !slices.Equal(ids, []string{owner, child}) {
		t.Fatalf("ConversationIDs = %v, %v", ids, err)
	}
	if found, err := facet.LineageOwner(t.Context(), child); err != nil || found != owner {
		t.Fatalf("LineageOwner = %q, %v", found, err)
	}
	if marks, err := facet.Marks(t.Context(), owner, child); err != nil || !marks.Receipt || marks.Adopted || marks.Owner != owner {
		t.Fatalf("Marks = %+v, %v", marks, err)
	}
	if lineages, err := facet.Lineages(t.Context()); err != nil || len(lineages) != 1 || !slices.Equal(lineages[0].Segments, []string{owner, child}) {
		t.Fatalf("Lineages = %+v, %v", lineages, err)
	}
	if head, at, err := facet.HandoffHead(t.Context(), child); err != nil || head != owner || at != child {
		t.Fatalf("HandoffHead = %q, %q, %v", head, at, err)
	}
	if ids, err := facet.BootIDs(t.Context()); err != nil || !slices.Equal(ids, []string{owner}) {
		t.Fatalf("BootIDs = %v, %v", ids, err)
	}
	if had, err := facet.HasHistory(t.Context(), owner); err != nil || !had {
		t.Fatalf("HasHistory(parent) = %v, %v", had, err)
	}
	if had, err := facet.HasHistory(t.Context(), child); err != nil || had {
		t.Fatalf("HasHistory(fresh child) = %v, %v", had, err)
	}
	refusedWith(t, facet.ResetTarget(t.Context(), epoch, owner, bindingEntry("local-child-2")), fault.ReasonAdmissionConflict,
		"reset of superseded segment")
	fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
		VALUES ('w1', ?, 'compute', ?, 1, 'running', 'd')`, child, int64(epoch))
	refusedWith(t, facet.ResetTarget(t.Context(), epoch, child, bindingEntry("local-child-2")), fault.ReasonSessionBusy, "running execution")
	fencedExec(t, st, `UPDATE worker_executions SET status = 'unknown' WHERE execution_id = 'w1'`)
	refusedWith(t, facet.ResetTarget(t.Context(), epoch, child, bindingEntry("local-child-2")), fault.ReasonUnknownExecution,
		"unknown execution")
	if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE id = 'local-child-2'`); n != 0 {
		t.Fatal("refused ResetTarget inserted child row")
	}
}

// TestResetTargetMakesTheChildFromThePolicy checks inherited and stripped fields on reset children, queued follower allowance, and error
// cases (upstream reset_local_target, _publish_child_session_row, test_target_advance_allows_queued_follower_and_refuses_started_head).
func TestResetTargetMakesTheChildFromThePolicy(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	binding := localBinding("req-child")
	binding.Policy["model"], binding.Policy["cwd"] = "model-b", "/policy"
	reservedLocal(t, st, epoch, binding)
	owner, child := binding.Session, "local-child-made"
	fencedExec(t, st, `UPDATE sessions SET project_id = 'p-1', pinned = 1, archived = 1, billing_provider = 'vendor-a',
		billing_base_url = 'https://a.example', billing_mode = 'metered', tool_names = '["read"]', effort = 'high' WHERE id = ?`, owner)
	ledgerInsert(t, st, "queued-follower", owner, "[]", "queued", "", int64(epoch), nil)
	if err := facet.ResetTarget(ctx, epoch, owner, bindingEntry(child)); err != nil {
		t.Fatalf("ResetTarget with queued follower: %v", err)
	}
	for query, want := range map[string]string{
		`SELECT surface FROM sessions WHERE id = ?`:           "tui",
		`SELECT model FROM sessions WHERE id = ?`:             "model-b",
		`SELECT cwd FROM sessions WHERE id = ?`:               "/policy",
		`SELECT session_key FROM sessions WHERE id = ?`:       binding.Route,
		`SELECT chat_id FROM sessions WHERE id = ?`:           owner,
		`SELECT user_id FROM sessions WHERE id = ?`:           "uid:7",
		`SELECT tool_names FROM sessions WHERE id = ?`:        `["read"]`,
		`SELECT effort FROM sessions WHERE id = ?`:            "high",
		`SELECT billing_provider FROM sessions WHERE id = ?`:  "vendor-a",
		`SELECT billing_base_url FROM sessions WHERE id = ?`:  "https://a.example",
		`SELECT billing_mode FROM sessions WHERE id = ?`:      "metered",
		`SELECT owner FROM sessions WHERE id = ?`:             st.self(),
		`SELECT created_by FROM sessions WHERE id = ?`:        st.self(),
		`SELECT conversation_id FROM sessions WHERE id = ?`:   child,
		`SELECT relation FROM sessions WHERE id = ?`:          "",
		`SELECT parent_session_id FROM sessions WHERE id = ?`: owner,
	} {
		if got := fencedText(t, st, query, child); got != want {
			t.Errorf("%s = %q, want %q", query, got, want)
		}
	}
	if got := fencedText(t, st, `SELECT COALESCE(project_id, 'unset') || '|' || pinned || '|' || archived FROM sessions WHERE id = ?`,
		child); got != "unset|0|0" {
		t.Errorf("reset child inherited project/pinned/archived = %q, want unset|0|0", got)
	}
	if got := fencedText(t, st, `SELECT owner || '|' || end_reason FROM sessions WHERE id = ?`, owner); got != "|"+sessions.EndReset {
		t.Fatalf("reset parent = %q", got)
	}
	if got := fencedText(t, st, `SELECT status FROM admissions WHERE admission_id = 'queued-follower'`); got != "queued" {
		t.Fatalf("queued follower status = %s, want queued", got)
	}
	ledgerInsert(t, st, "started-head", owner, "[]", "started", "", int64(epoch), 1)
	refusedWith(t, facet.ResetTarget(ctx, epoch, child, bindingEntry("local-child-next")), fault.ReasonSessionBusy, "started admission")
	fencedExec(t, st, `UPDATE admissions SET status = 'terminal', outcome = 'completed' WHERE admission_id = 'started-head'`)
	refusedWith(t, facet.ResetTarget(ctx, epoch, "local-missing", bindingEntry("local-child-next")), fault.ReasonAdmissionConflict,
		"missing parent")
	refusedWith(t, facet.ResetTarget(ctx, epoch, child, map[string]any{"created_at": "2026-01-02T03:04:05+00:00"}),
		fault.ReasonInvalidParams, "entry missing session_id")
	refusedWith(t, facet.ResetTarget(ctx, epoch, child, bindingEntry(owner)), fault.ReasonAdmissionConflict, "duplicate child ID")
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('plain-parent', 'default', 'tui', 'tui', 1)`)
	refusedWith(t, facet.ResetTarget(ctx, epoch, "plain-parent", bindingEntry("local-child-next")), fault.ReasonStorageUnavailable,
		"unreceipted parent")
	fencedExec(t, st, `UPDATE sessions SET ended_at = 9, end_reason = ? WHERE id = 'plain-parent'`, sessions.EndCompression)
	refusedWith(t, facet.ResetTarget(ctx, epoch, "plain-parent", bindingEntry("local-child-next")), fault.ReasonAdmissionConflict,
		"compression-ended parent")
	if err := facet.ResetTarget(ctx, epoch, child, bindingEntry("local-child-next")); err != nil {
		t.Fatalf("ResetTarget after refusals: %v", err)
	}
	if stored, err := facet.Receipt(ctx, owner); err != nil || !slices.Equal(stored.Lineage, []string{owner, child, "local-child-next"}) {
		t.Fatalf("receipt after two resets = %+v, %v", stored, err)
	}
}

// TestEndIdleEndsOnlyAnIdleTarget verifies idle closing checks against active workers/admissions (upstream
// test_end_idle_stamps_only_an_idle_open_target).
func TestEndIdleEndsOnlyAnIdleTarget(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	binding := localBinding("req-1")
	reservedLocal(t, st, epoch, binding)
	session := binding.Session
	if n, err := facet.EndIdle(t.Context(), epoch, session, "local-missing", "x"); err != nil || n != 0 {
		t.Fatalf("EndIdle(missing) = %d, %v", n, err)
	}
	fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
		VALUES ('w1', ?, 'compute', ?, 0, 'registered', 'd')`, session, int64(epoch))
	if n, err := facet.EndIdle(t.Context(), epoch, session, session, sessions.EndIdle); err != nil || n != 0 {
		t.Fatalf("EndIdle with live worker = %d, %v", n, err)
	}
	fencedExec(t, st, `UPDATE worker_executions SET status = 'terminal' WHERE execution_id = 'w1'`)
	ledgerInsert(t, st, "waiting", session, "[]", "queued", "", int64(epoch), nil)
	if n, err := facet.EndIdle(t.Context(), epoch, session, session, sessions.EndIdle); err != nil || n != 0 {
		t.Fatalf("EndIdle with queued admission = %d, %v", n, err)
	}
	fencedExec(t, st, `UPDATE admissions SET status = 'terminal', outcome = 'completed' WHERE admission_id = 'waiting'`)
	_, err := facet.EndIdle(t.Context(), epoch+100, session, session, sessions.EndIdle)
	staleEpoch(t, err, "stale epoch")
	if n, err := facet.EndIdle(t.Context(), epoch, session, "local-missing", sessions.EndIdle); err != nil || n != 0 {
		t.Fatalf("EndIdle(missing) = %d, %v", n, err)
	}
	if n, err := facet.EndIdle(t.Context(), epoch, session, session, sessions.EndIdle); err != nil || n != 1 {
		t.Fatalf("EndIdle(idle) = %d, %v", n, err)
	}
	if n, err := facet.EndIdle(t.Context(), epoch, session, session, sessions.EndIdle); err != nil || n != 0 {
		t.Fatalf("EndIdle(already ended) = %d, %v", n, err)
	}
	if got := fencedText(t, st, `SELECT end_reason FROM sessions WHERE id = ?`, session); got != sessions.EndIdle {
		t.Fatalf("end_reason = %q", got)
	}
}

func TestReserveAdoptsUnroutedLocalHistory(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('old-cli', 'default', 'cli', 'cli', 1)`)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('old-chat', 'default', 'telegram', 'telegram', 1)`)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('old-bound', 'default', 'tui', 'tui', 1)`)
	fencedExec(t, st, `INSERT INTO history_controls (session_id, binding) VALUES ('old-bound', ?)`, authority.ControlBinding("default", "uid:8"))
	scan, err := facet.AdoptionScan(t.Context())
	if err != nil || !slices.Equal(scan.IDs, []string{"old-bound", "old-cli"}) || len(scan.Bound) != 0 {
		t.Fatalf("AdoptionScan before = %+v, %v", scan, err)
	}
	_, err = facet.Reserve(t.Context(), epoch, adoptedBinding("old-chat"), nil, nil)
	refusedWith(t, err, fault.ReasonNotFound, "chat surface session")
	_, err = facet.Reserve(t.Context(), epoch, adoptedBinding("old-bound"), nil, nil)
	refusedWith(t, err, fault.ReasonPermissionDenied, "session bound to another owner")
	_, err = facet.Reserve(t.Context(), epoch, adoptedBinding("old-missing"), nil, nil)
	refusedWith(t, err, fault.ReasonNotFound, "missing session")
	receipt := reservedLocal(t, st, epoch, adoptedBinding("old-cli"))
	if receipt.Adopted != "old-cli" {
		t.Fatalf("adopted receipt = %+v", receipt)
	}
	for query, want := range map[string]string{
		`SELECT surface FROM sessions WHERE id = 'old-cli'`:                                                "cli",
		`SELECT session_key FROM sessions WHERE id = 'old-cli'`:                                            "route:req-old-cli",
		`SELECT chat_id FROM sessions WHERE id = 'old-cli'`:                                                "old-cli",
		`SELECT user_id FROM sessions WHERE id = 'old-cli'`:                                                "uid:7",
		`SELECT json_extract(value, '$.adopted_session_id') FROM state_meta WHERE key = 'adopted:old-cli'`: "old-cli",
	} {
		if got := fencedText(t, st, query); got != want {
			t.Fatalf("%s = %q, want %q", query, got, want)
		}
	}
	if tip, err := facet.ValidateLineage(t.Context(), receipt); err != nil || tip != "old-cli" {
		t.Fatalf("ValidateLineage(adopted) = %q, %v", tip, err)
	}
	forged := receipt
	forged.Profile = "work"
	if _, err := facet.ValidateLineage(t.Context(), forged); err == nil {
		t.Fatal("ValidateLineage succeeded despite mismatched profile in adoption binding")
	}
	if marks, err := facet.Marks(t.Context(), "old-cli", ""); err != nil || !marks.Receipt || !marks.Adopted || marks.Owner != "" {
		t.Fatalf("Marks(old-cli) = %+v, %v", marks, err)
	}
	if scan, err := facet.AdoptionScan(t.Context()); err != nil || !scan.Bound["old-cli"] {
		t.Fatalf("AdoptionScan after = %+v, %v", scan, err)
	}
}

// TestReserveAdoptionArmRefusesInItsOrder checks adoption validation precedence and transactional rollback on refusal (upstream
// test_legacy_arm_refusals, test_legacy_arm_binds_an_unrouted_local_row, validate_legacy_row, bind_legacy_target).
func TestReserveAdoptionArmRefusesInItsOrder(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	row := func(id, profile, surface, user, key string) {
		t.Helper()
		fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, user_id, session_key, started_at)
			VALUES (?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), 1)`, id, profile, surface, surface, user, key)
	}
	row("old-2", "default", "tui", "", "")
	wrong := adoptedBinding("old-2")
	wrong.Adopted = "old-other"
	_, err := facet.Reserve(ctx, epoch, wrong, nil, nil)
	refusedWith(t, err, fault.ReasonStorageUnavailable, "mismatched adopted session ID")
	_, err = facet.Reserve(ctx, epoch, adoptedBinding("old-missing"), nil, nil)
	refusedWith(t, err, fault.ReasonNotFound, "missing session")
	for _, c := range []struct{ id, profile, surface, user, key, what string }{
		{"old-api", "default", authority.APISource, "", "", "API surface session"},
		{"old-foreign", "default", "cli", "uid:9", "", "session owned by another user"},
		{"old-routed", "default", "cli", "", "route:occupied", "already-routed session"},
		{"old-work", "work", "cli", "", "", "other-profile session"},
	} {
		row(c.id, c.profile, c.surface, c.user, c.key)
		_, err := facet.Reserve(ctx, epoch, adoptedBinding(c.id), nil, nil)
		refusedWith(t, err, fault.ReasonNotFound, c.what)
	}
	row("old-summarized", "default", "cli", "", "")
	fencedExec(t, st, `UPDATE sessions SET ended_at = 2, end_reason = ? WHERE id = 'old-summarized'`, sessions.EndCompression)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, relation, parent_session_id, started_at)
		VALUES ('old-summarized-next', 'default', 'cli', 'cli', ?, 'old-summarized', 3)`, sessions.RelationContinuation)
	_, err = facet.Reserve(ctx, epoch, adoptedBinding("old-summarized"), nil, nil)
	refusedWith(t, err, fault.ReasonAdmissionConflict, "session with compression continuation")
	row("old-busy", "default", "cli", "", "")
	ledgerInsert(t, st, "old-busy-input", "old-busy", "[]", "queued", "", int64(epoch), nil)
	_, err = facet.Reserve(ctx, epoch, adoptedBinding("old-busy"), nil, nil)
	refusedWith(t, err, fault.ReasonSessionBusy, "session with queued admission")
	row("old-taken", "default", "cli", "", "")
	fencedExec(t, st, `INSERT INTO state_meta (key, value) VALUES (?, NULL)`, adoptedPrefix+"old-taken")
	_, err = facet.Reserve(ctx, epoch, adoptedBinding("old-taken"), nil, nil)
	refusedWith(t, err, fault.ReasonStorageUnavailable, "already-adopted session")
	fencedExec(t, st, `INSERT INTO session_turn_leases (conversation_id, holder, acquired_at, expires_at) VALUES ('old-2', ?, ?, ?)`,
		authority.LeaseHolder(st.self(), "turn"), now(), now()+300)
	if _, err := facet.Reserve(ctx, epoch, adoptedBinding("old-2"), nil, nil); !errors.Is(err, fault.ErrTurnLeaseLost) {
		t.Fatalf("Reserve(leased session) = %v, want ErrTurnLeaseLost", err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE session_key IS NOT NULL AND id <> 'old-routed'`); n != 0 {
		t.Fatalf("refused adoptions routed %d sessions", n)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM session_receipts`); n != 0 {
		t.Fatalf("refused adoptions created %d receipts", n)
	}
	fencedExec(t, st, `DELETE FROM session_turn_leases WHERE conversation_id = 'old-2'`)
	if made, err := facet.Reserve(ctx, epoch, adoptedBinding("old-2"), nil, nil); err != nil || !made.Created ||
		!slices.Equal(made.Binding.Lineage, []string{"old-2"}) || made.Binding.Adopted != "old-2" {
		t.Fatalf("Reserve after releasing turn lease = %+v, %v", made, err)
	}
	row("old-mine", "default", "cli", "uid:7", "")
	reservedLocal(t, st, epoch, adoptedBinding("old-mine"))
	row("old-controlled", "default", "acp", "", "")
	fencedExec(t, st, `INSERT INTO history_controls (session_id, binding) VALUES ('old-controlled', ?)`, authority.ControlBinding("default", "uid:7"))
	reservedLocal(t, st, epoch, adoptedBinding("old-controlled"))
}

// TestValidateLineageChecksTheRootAndEachResetHop verifies root binding, LocalID matching, and _reset_from markers (upstream
// legacy_lineage_root, validate_local_lineage).
func TestValidateLineageChecksTheRootAndEachResetHop(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('old-root', 'default', 'tui', 'tui', 1)`)
	adopted := reservedLocal(t, st, epoch, adoptedBinding("old-root"))
	valid := func(receipt authority.Binding, what string) {
		t.Helper()
		if _, err := facet.ValidateLineage(ctx, receipt); err != nil {
			t.Fatalf("ValidateLineage(%s): %v", what, err)
		}
	}
	broken := func(receipt authority.Binding, what string) {
		t.Helper()
		_, err := facet.ValidateLineage(ctx, receipt)
		refusedWith(t, err, fault.ReasonStorageUnavailable, what)
		if refusal, _ := fault.Refused(err); refusal.Field != "lineage" {
			t.Fatalf("%s error field = %q, want lineage", what, refusal.Field)
		}
	}
	valid(adopted, "valid adopted receipt")
	other := adopted
	other.Adopted = "old-elsewhere"
	broken(other, "adopted ID != creation ID")
	stray := adopted
	stray.Principal = "uid:8"
	broken(stray, "mismatched principal on adopted receipt")
	record := fencedText(t, st, `SELECT value FROM state_meta WHERE key = ?`, adoptedPrefix+"old-root")
	fencedExec(t, st, `UPDATE state_meta SET value = 'not json' WHERE key = ?`, adoptedPrefix+"old-root")
	broken(adopted, "corrupt adoption binding JSON")
	fencedExec(t, st, `DELETE FROM state_meta WHERE key = ?`, adoptedPrefix+"old-root")
	broken(adopted, "missing adoption binding")
	fencedExec(t, st, `INSERT INTO state_meta (key, value) VALUES (?, ?)`, adoptedPrefix+"old-root", record)
	valid(adopted, "restored adoption binding")

	binding := localBinding("req-root")
	local := reservedLocal(t, st, epoch, binding)
	forged := local
	forged.Request = "req-other"
	broken(forged, "creation ID != LocalID")
	if err := facet.ResetTarget(ctx, epoch, binding.Session, bindingEntry("local-root-child")); err != nil {
		t.Fatal(err)
	}
	moved, err := facet.Receipt(ctx, binding.Session)
	if err != nil {
		t.Fatal(err)
	}
	valid(moved, "reset receipt")
	marker := fencedText(t, st, `SELECT model_config FROM sessions WHERE id = 'local-root-child'`)
	for what, config := range map[string]any{
		"nil model_config":               nil,
		"missing marker":                 `{"other":1}`,
		"marker targeting wrong session": `{"` + resetMarker + `":"someone-else"}`,
		"non-object model_config":        `[1]`,
	} {
		fencedExec(t, st, `UPDATE sessions SET model_config = ? WHERE id = 'local-root-child'`, config)
		broken(moved, what)
	}
	fencedExec(t, st, `UPDATE sessions SET model_config = ? WHERE id = 'local-root-child'`, marker)
	valid(moved, "restored reset marker")
}

// TestAdvanceReceiptMovesTheConversationToTheContinuation checks receipt/route advancement on compression continuations and error handling
// (upstream advance_local_target, _commit_local_target, publish_compression_child).
func TestAdvanceReceiptMovesTheConversationToTheContinuation(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	advance := func(parent, child string, entry map[string]any) error {
		t.Helper()
		return st.write(ctx, func(tx *sql.Tx) error { return advanceReceipt(ctx, tx, parent, child, entry) })
	}
	summarized := func(request, continuation string) authority.NewBinding {
		t.Helper()
		binding := localBinding(request)
		reservedLocal(t, st, epoch, binding)
		fencedExec(t, st, `UPDATE gateway_routing SET entry_json = json_set(entry_json, '$.display_name', 'Saved') WHERE session_key = ?`,
			binding.Route)
		fencedExec(t, st, `UPDATE sessions SET ended_at = 2, end_reason = ? WHERE id = ?`, sessions.EndCompression, binding.Session)
		fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, relation, parent_session_id, conversation_id, session_key,
			chat_id, user_id, started_at) VALUES (?, 'default', 'tui', 'tui', ?, ?, ?, ?, ?, 'uid:7', 3)`, continuation, sessions.RelationContinuation,
			binding.Session, binding.Session, binding.Route, binding.Session)
		return binding
	}
	moved := func(binding authority.NewBinding, continuation string) {
		t.Helper()
		receipt, err := facet.Receipt(ctx, binding.Session)
		if err != nil || receipt.Target() != continuation || !slices.Equal(receipt.Lineage, []string{binding.Session, continuation}) {
			t.Fatalf("advanced receipt = %+v, %v", receipt, err)
		}
		if !jsonx.Equal(receipt.Entry["display_name"], "Saved") {
			t.Fatalf("advanced receipt did not inherit route entry fields: %v", receipt.Entry)
		}
		if tip, err := facet.ValidateLineage(ctx, receipt); err != nil || tip != continuation {
			t.Fatalf("ValidateLineage(advanced) = %q, %v", tip, err)
		}
		if got := fencedText(t, st, `SELECT json_extract(entry_json, '$.session_id') || '|' || json_extract(entry_json, '$.display_name')
			FROM gateway_routing WHERE session_key = ?`, binding.Route); got != continuation+"|Saved" {
			t.Fatalf("advanced route = %q", got)
		}
		if got := fencedText(t, st, `SELECT runtime_revision FROM sessions WHERE id = ?`, binding.Session); got != "1" {
			t.Fatalf("runtime_revision = %s, want 1", got)
		}
	}

	first := summarized("req-advance", "cont-advance")
	// Malformed/non-object/sessionless routing entries return storage_unavailable, while null routing entries return admission_conflict
	// (upstream advance_local_target, _routed_entry).
	routedText := fencedText(t, st, `SELECT entry_json FROM gateway_routing WHERE session_key = ?`, first.Route)
	for _, entry := range []string{`{session_id: "` + first.Session + `"}`, `"text"`, `[1]`, `{"display_name":"Saved"}`} {
		fencedExec(t, st, `UPDATE gateway_routing SET entry_json = ? WHERE session_key = ?`, entry, first.Route)
		refusedWith(t, advance(first.Session, "cont-advance", nil), fault.ReasonStorageUnavailable, "invalid routing entry "+entry)
	}
	fencedExec(t, st, `UPDATE gateway_routing SET entry_json = 'null' WHERE session_key = ?`, first.Route)
	refusedWith(t, advance(first.Session, "cont-advance", nil), fault.ReasonAdmissionConflict, "null routing entry")
	fencedExec(t, st, `UPDATE gateway_routing SET entry_json = ? WHERE session_key = ?`, routedText, first.Route)
	fencedExec(t, st, `UPDATE gateway_routing SET entry_json = json_set(entry_json, '$.session_id', 'elsewhere') WHERE session_key = ?`,
		first.Route)
	refusedWith(t, advance(first.Session, "cont-advance", nil), fault.ReasonAdmissionConflict, "route moved elsewhere")
	fencedExec(t, st, `UPDATE gateway_routing SET entry_json = json_set(entry_json, '$.session_id', ?) WHERE session_key = ?`, first.Session,
		first.Route)
	refusedWith(t, advance("cont-advance", "cont-further", nil), fault.ReasonStorageUnavailable, "mismatched receipt target")
	for _, c := range []struct{ id, chat string }{{"seg-bare", ""}, {"seg-chat", "tg-chat"}} {
		fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, chat_id, started_at) VALUES (?, 'default', 'tui', 'tui',
			NULLIF(?, ''), 1)`, c.id, c.chat)
		if err := advance(c.id, "cont-bare", nil); err != nil {
			t.Fatalf("advance(%s): %v", c.id, err)
		}
	}
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, chat_id, started_at) VALUES ('seg-local', 'default', 'tui', 'tui',
		'local-gone', 1)`)
	refusedWith(t, advance("seg-local", "cont-bare", nil), fault.ReasonStorageUnavailable, "missing receipt for local chat_id")
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, chat_id, started_at) VALUES ('seg-adopted', 'default', 'tui', 'tui',
		'adopted-gone', 1)`)
	fencedExec(t, st, `INSERT INTO state_meta (key, value) VALUES (?, '{}')`, adoptedPrefix+"adopted-gone")
	refusedWith(t, advance("seg-adopted", "cont-bare", nil), fault.ReasonStorageUnavailable, "missing receipt for adopted chat_id")
	if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE runtime_revision <> 0`); n != 0 {
		t.Fatalf("refused advances incremented %d runtime revisions", n)
	}
	if err := advance(first.Session, "cont-advance", nil); err != nil {
		t.Fatalf("advanceReceipt: %v", err)
	}
	moved(first, "cont-advance")

	second := summarized("req-advance-empty", "cont-empty")
	if err := advance(second.Session, "cont-empty", map[string]any{}); err != nil {
		t.Fatalf("advanceReceipt(empty entry): %v", err)
	}
	moved(second, "cont-empty")
}

// TestAdoptCompressionAppendsUntrackedSteps verifies idempotent adoption of unreceipted compression continuations while preserving route
// metadata (upstream adopt_untracked_compression, _commit_local_target).
func TestAdoptCompressionAppendsUntrackedSteps(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	binding := localBinding("req-1")
	receipt := reservedLocal(t, st, epoch, binding)
	owner := binding.Session
	if adoptable, err := facet.CompressionAdoptable(t.Context(), receipt); err != nil || adoptable {
		t.Fatalf("CompressionAdoptable(no steps) = %v, %v", adoptable, err)
	}
	fencedExec(t, st, `UPDATE gateway_routing SET entry_json = json_set(entry_json, '$.display_name', 'Kept') WHERE session_key = ?`,
		binding.Route)
	fencedExec(t, st, `UPDATE sessions SET ended_at = 2, end_reason = ? WHERE id = ?`, sessions.EndCompression, owner)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, relation, parent_session_id, conversation_id, session_key, chat_id, user_id,
		started_at) VALUES ('cont-1', 'default', 'tui', 'tui', ?, ?, ?, ?, ?, 'uid:7', 3)`, sessions.RelationContinuation, owner, owner, binding.Route, owner)
	if adoptable, err := facet.CompressionAdoptable(t.Context(), receipt); err != nil || !adoptable {
		t.Fatalf("CompressionAdoptable(with step) = %v, %v", adoptable, err)
	}
	restorable, err := facet.Restorable(t.Context(), receipt)
	if err != nil || restorable.Target() != "cont-1" || !slices.Equal(restorable.Lineage, []string{owner, "cont-1"}) {
		t.Fatalf("Restorable = %+v, %v", restorable, err)
	}
	if _, err := facet.ValidateLineage(t.Context(), receipt); err == nil {
		t.Fatal("ValidateLineage succeeded despite unadopted continuation")
	}
	stale := receipt
	stale.Route = "route:other"
	if err := facet.AdoptCompression(t.Context(), epoch, owner, stale); err != nil {
		t.Fatal(err)
	}
	if got := fencedText(t, st, `SELECT target_id FROM session_receipts WHERE session_id = ?`, owner); got != owner {
		t.Fatalf("stale AdoptCompression moved target to %q", got)
	}
	if err := facet.AdoptCompression(t.Context(), epoch, owner, receipt); err != nil {
		t.Fatalf("AdoptCompression: %v", err)
	}
	moved, err := facet.Receipt(t.Context(), owner)
	if err != nil || moved.Target() != "cont-1" || !slices.Equal(moved.Lineage, []string{owner, "cont-1"}) {
		t.Fatalf("adopted receipt = %+v, %v", moved, err)
	}
	if _, found := moved.Entry["display_name"]; found {
		t.Fatalf("adopted receipt copied extraneous route fields: %v", moved.Entry)
	}
	if got := fencedText(t, st, `SELECT json_extract(entry_json, '$.session_id') || '|' || json_extract(entry_json, '$.display_name')
		FROM gateway_routing WHERE session_key = ?`, binding.Route); got != "cont-1|Kept" {
		t.Fatalf("updated route = %q, want cont-1|Kept", got)
	}
	if err := facet.AdoptCompression(t.Context(), epoch, owner, receipt); err != nil {
		t.Fatal(err)
	}
	if got := fencedText(t, st, `SELECT runtime_revision FROM sessions WHERE id = ?`, owner); got != "1" {
		t.Fatalf("idempotent AdoptCompression bumped revision to %s", got)
	}
}

// TestLocalWritesRollBackWhole checks atomic rollback on failure at any statement inside local receipt mutations (upstream
// test_reserve_is_one_write, test_reserve_crash_windows_publish_nothing_then_retry_exactly_once, test_reserve_legacy_arm_is_one_write,
// test_adopt_untracked_compression_is_one_write, test_reset_target_is_one_write, test_end_idle_is_one_write,
// test_release_handed_off_receipts_is_one_write).
func TestLocalWritesRollBackWhole(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	for n, event := range []string{"BEFORE INSERT ON gateway_routing", "BEFORE INSERT ON session_receipts", "AFTER INSERT ON session_receipts"} {
		binding := localBinding(fmt.Sprintf("req-window-%d", n))
		localRolledBack(t, st, "Reserve", event, func() error {
			_, err := facet.Reserve(ctx, epoch, binding, nil, nil)
			return err
		})
		if replay, err := facet.Reserve(ctx, epoch, binding, nil, nil); err != nil || replay.Created {
			t.Fatalf("retry after Reserve rollback = %+v, %v, want replay", replay, err)
		}
	}

	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('old-cli', 'default', 'cli', 'cli', 1)`)
	localRolledBack(t, st, "adoption Reserve", "BEFORE INSERT ON session_receipt_segments", func() error {
		_, err := facet.Reserve(ctx, epoch, adoptedBinding("old-cli"), nil, nil)
		return err
	})

	reset := localBinding("req-reset")
	reservedLocal(t, st, epoch, reset)
	localRolledBack(t, st, "ResetTarget", "BEFORE UPDATE OF runtime_generation ON sessions", func() error {
		return facet.ResetTarget(ctx, epoch, reset.Session, bindingEntry("local-reset-child"))
	})

	compressed := localBinding("req-compressed")
	receipt := reservedLocal(t, st, epoch, compressed)
	fencedExec(t, st, `UPDATE sessions SET ended_at = 2, end_reason = ? WHERE id = ?`, sessions.EndCompression, compressed.Session)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, relation, parent_session_id, conversation_id, session_key, chat_id,
		user_id, started_at) VALUES ('cont-rolled', 'default', 'tui', 'tui', ?, ?, ?, ?, ?, 'uid:7', 3)`, sessions.RelationContinuation,
		compressed.Session, compressed.Session, compressed.Route, compressed.Session)
	localRolledBack(t, st, "AdoptCompression", "BEFORE UPDATE OF runtime_revision ON sessions", func() error {
		return facet.AdoptCompression(ctx, epoch, compressed.Session, receipt)
	})

	idle := localBinding("req-idle")
	reservedLocal(t, st, epoch, idle)
	localRolledBack(t, st, "EndIdle", "BEFORE INSERT ON conversation_generations", func() error {
		_, err := facet.EndIdle(ctx, epoch, idle.Session, idle.Session, sessions.EndIdle)
		return err
	})

	movedBinding := localBinding("req-moved")
	reservedLocal(t, st, epoch, movedBinding)
	if err := facet.ResetTarget(ctx, epoch, movedBinding.Session, bindingEntry("local-moved-child")); err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `UPDATE sessions SET session_key = 'tg:7', surface = 'telegram', chat_id = '7' WHERE id = 'local-moved-child'`)
	localRolledBack(t, st, "ReleaseHandedOff", "BEFORE DELETE ON session_receipts", func() error {
		_, err := facet.ReleaseHandedOff(ctx, epoch, []string{"telegram"})
		return err
	})
	if got := fencedText(t, st, `SELECT session_key FROM sessions WHERE id = ?`, movedBinding.Session); got != "tg:7" {
		t.Fatalf("first segment session_key = %q, want tg:7", got)
	}
}

// TestLocalReadsAnswerFromTheReceipts checks HandoffHead, BootIDs, Lineages, AdoptionScan, Marks, and HasHistory queries (upstream
// handoff_head, local_receipt_ids, local_lineages, legacy_adoption_scan, binding_marks, target_has_history).
func TestLocalReadsAnswerFromTheReceipts(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	for _, row := range []struct {
		id, surface string
		started     int
	}{{"scan-b", "cli", 2}, {"scan-a", "tui", 2}, {"scan-c", "acp", 1}, {"scan-chat", "telegram", 0}, {"scan-api", authority.APISource, 0}} {
		fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES (?, 'default', ?, ?, ?)`, row.id, row.surface,
			row.surface, row.started)
	}
	if scan, err := facet.AdoptionScan(ctx); err != nil || !slices.Equal(scan.IDs, []string{"scan-c", "scan-a", "scan-b"}) || len(scan.Bound) != 0 {
		t.Fatalf("AdoptionScan = %+v, %v", scan, err)
	}

	fencedExec(t, st, `UPDATE sessions SET ended_at = 2, end_reason = ? WHERE id = 'scan-c'`, sessions.EndCompression)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, relation, parent_session_id, started_at) VALUES ('scan-c-next', 'default',
		'acp', 'acp', ?, 'scan-c', 3)`, sessions.RelationContinuation)
	for session, want := range map[string]string{"scan-c": "scan-c-next", "scan-c-next": "scan-c-next", "missing": "missing"} {
		if owner, head, err := facet.HandoffHead(ctx, session); err != nil || owner != "" || head != want {
			t.Fatalf("HandoffHead(%s) = %q, %q, %v, want '', %s", session, owner, head, err, want)
		}
	}
	if marks, err := facet.Marks(ctx, "scan-a", "scan-a"); err != nil || marks != (authority.Marks{}) {
		t.Fatalf("Marks(unreceipted) = %+v, %v", marks, err)
	}

	boot := map[string]string{}
	for _, name := range []string{"open", "ended", "queued", "closed", "compressed"} {
		binding := localBinding("req-boot-" + name)
		reservedLocal(t, st, epoch, binding)
		boot[name] = binding.Session
		if name != "open" {
			fencedExec(t, st, `UPDATE sessions SET ended_at = 5, end_reason = ? WHERE id = ?`, sessions.EndIdle, binding.Session)
		}
	}
	ledgerInsert(t, st, "boot-waiting", boot["queued"], "[]", "queued", "", int64(epoch), nil)
	fencedExec(t, st, `INSERT INTO state_meta (key, value) VALUES (?, '{}')`, closePrefix+boot["closed"])
	fencedExec(t, st, `UPDATE sessions SET end_reason = ? WHERE id = ?`, sessions.EndCompression, boot["compressed"])
	ids, err := facet.BootIDs(ctx)
	want := []string{boot["open"], boot["queued"], boot["closed"], boot["compressed"]}
	if slices.Sort(ids); err != nil || !slices.Equal(ids, slices.Sorted(slices.Values(want))) {
		t.Fatalf("BootIDs = %v, %v, want %v", ids, err, want)
	}
	if ids, err := facet.LocalIDs(ctx); err != nil || len(ids) != 5 || !slices.IsSorted(ids) {
		t.Fatalf("LocalIDs = %v, %v", ids, err)
	}

	fencedExec(t, st, `UPDATE session_receipts SET lineage_json = '{"no":"list"}' WHERE session_id = ?`, boot["open"])
	fencedExec(t, st, `UPDATE session_receipts SET lineage_json = ? WHERE session_id = ?`, `["`+boot["ended"]+`", 1, null]`, boot["ended"])
	if lineages, err := facet.Lineages(ctx); err != nil || len(lineages) != 1 || lineages[0].Owner != boot["ended"] ||
		!slices.Equal(lineages[0].Segments, []string{boot["ended"]}) {
		t.Fatalf("Lineages = %+v, %v", lineages, err)
	}

	for id, setup := range map[string]string{
		"has-message": `INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('has-message', 'user', 'hello', 1, 'u1')`,
		"has-admission": `INSERT INTO admissions (admission_id, request_id, principal_id, session_id, lineage_json, payload_json, payload_digest, intent,
			status, created_at) VALUES ('a-history', 'r', 'local:p', 'has-admission', '[]', '{}', 'd', 'queue', 'terminal', 1)`,
		"has-worker": `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
			VALUES ('w-history', 'has-worker', 'compute', 1, 1, 'terminal', 'd')`,
		"has-child": `INSERT INTO sessions (id, profile, source, surface, parent_session_id, started_at) VALUES ('child-of', 'default', 'tui', 'tui',
			'has-child', 1)`,
		"has-nothing": "",
	} {
		fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES (?, 'default', 'tui', 'tui', 1)`, id)
		if setup != "" {
			fencedExec(t, st, setup)
		}
		if had, err := facet.HasHistory(ctx, id); err != nil || had != (setup != "") {
			t.Errorf("HasHistory(%s) = %v, %v", id, had, err)
		}
	}
}

func localRefusedOn(t *testing.T, err error, reason, field, what string) {
	t.Helper()
	refusedWith(t, err, reason, what)
	if refusal, _ := fault.Refused(err); refusal.Field != field {
		t.Fatalf("%s error field = %q, want %s", what, refusal.Field, field)
	}
}

func localPlanSteps(t *testing.T, st *store, query string, args ...any) []string {
	t.Helper()
	rows, err := readDB(t, st).QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	var steps []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		steps = append(steps, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return steps
}

// A session belongs to a local conversation only when its chat id matches the creation id and the receipt lineage lists it:
// the creation id owns itself, a reset segment is owned by the creation id, and a row that copied the chat id without being a
// segment owns only its own row. Marks returns the lineage owner only for a marked id (upstream
// test_lineage_owner_and_conversation_ids_follow_the_receipt, test_marks_ids_and_lineages, test_target_has_history_counts_messages_and_children).
func TestLineageOwnerFollowsTheReceiptLineageOnly(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	binding := localBinding("req-owner")
	reservedLocal(t, st, epoch, binding)
	sid := binding.Session
	if marks, err := facet.Marks(ctx, sid, sid); err != nil || marks != (authority.Marks{Receipt: true, Owner: sid}) {
		t.Fatalf("Marks(fresh receipt) = %+v, %v", marks, err)
	}
	if marks, err := facet.Marks(ctx, "other", sid); err != nil || marks != (authority.Marks{}) {
		t.Fatalf("Marks(unmarked id) = %+v, %v", marks, err)
	}
	if err := facet.ResetTarget(ctx, epoch, sid, bindingEntry("seg-owner-2")); err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, chat_id, started_at) VALUES ('copied', 'default', 'tui', 'tui', ?, 1)`, sid)
	for session, want := range map[string]string{sid: sid, "seg-owner-2": sid, "copied": "copied"} {
		if owner, err := facet.LineageOwner(ctx, session); err != nil || owner != want {
			t.Errorf("LineageOwner(%s) = %q, %v, want %q", session, owner, err, want)
		}
	}
	for session, want := range map[string][]string{sid: {sid, "seg-owner-2"}, "copied": {"copied"}} {
		if ids, err := facet.ConversationIDs(ctx, session); err != nil || !slices.Equal(ids, want) {
			t.Errorf("ConversationIDs(%s) = %v, %v, want %v", session, ids, err, want)
		}
	}
	if had, err := facet.HasHistory(ctx, "nowhere"); err != nil || had {
		t.Fatalf("HasHistory(missing) = %v, %v", had, err)
	}
}

// Untracked compression steps are adopted together, leaving Restorable matching the committed receipt with no remaining steps.
// Steps for another conversation are never adoptable, and an unreadable routing entry refuses adoption and reads as
// storage_unavailable while a null entry is ignored (upstream
// test_adopt_untracked_compression_appends_the_steps_once, test_restorable_judges_the_receipt_as_a_restore_would_commit_it,
// test_compression_steps_of_another_identity_are_not_adoptable, adoptable_compression, _routed_entry).
func TestAdoptCompressionTakesEveryUntrackedStep(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	step := func(parent, child, route, chat string, started int) {
		t.Helper()
		fencedExec(t, st, `UPDATE sessions SET ended_at = ?, end_reason = ? WHERE id = ?`, started, sessions.EndCompression, parent)
		fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, relation, parent_session_id, conversation_id, session_key, chat_id,
			user_id, started_at) VALUES (?, 'default', 'tui', 'tui', ?, ?, ?, ?, ?, 'uid:7', ?)`, child, sessions.RelationContinuation, parent, chat,
			route, chat, started)
	}
	routedTo := func(route string) string {
		t.Helper()
		return fencedText(t, st, `SELECT json_extract(entry_json, '$.session_id') FROM gateway_routing WHERE session_key = ?`, route)
	}
	binding := localBinding("req-steps")
	receipt := reservedLocal(t, st, epoch, binding)
	sid := binding.Session
	step(sid, "cmp-1", binding.Route, sid, 3)
	step("cmp-1", "cmp-2", binding.Route, sid, 4)
	judged, err := facet.Restorable(ctx, receipt)
	if err != nil || judged.Target() != "cmp-2" || !slices.Equal(judged.Lineage, []string{sid, "cmp-1", "cmp-2"}) {
		t.Fatalf("Restorable over two steps = %+v, %v", judged, err)
	}
	if stored, err := facet.Receipt(ctx, sid); err != nil || !sameReceipt(stored, receipt) || routedTo(binding.Route) != sid {
		t.Fatalf("Restorable wrote receipt %+v, %v or route %s", stored, err, routedTo(binding.Route))
	}
	if err := facet.AdoptCompression(ctx, epoch, sid, receipt); err != nil {
		t.Fatal(err)
	}
	adopted, err := facet.Receipt(ctx, sid)
	if err != nil || !sameReceipt(adopted, judged) || routedTo(binding.Route) != "cmp-2" {
		t.Fatalf("adopted receipt = %+v, %v, want %+v with route on cmp-2", adopted, err, judged)
	}
	if tip, err := facet.ValidateLineage(ctx, adopted); err != nil || tip != "cmp-2" {
		t.Fatalf("ValidateLineage(adopted) = %q, %v", tip, err)
	}
	if adoptable, err := facet.CompressionAdoptable(ctx, adopted); err != nil || adoptable {
		t.Fatalf("CompressionAdoptable after adoption = %v, %v", adoptable, err)
	}

	other := localBinding("req-foreign-steps")
	foreign := reservedLocal(t, st, epoch, other)
	step(other.Session, "cmp-x", other.Route, "someone", 5)
	if adoptable, err := facet.CompressionAdoptable(ctx, foreign); err != nil || adoptable {
		t.Fatalf("CompressionAdoptable over another conversation step = %v, %v", adoptable, err)
	}

	unread := localBinding("req-unread-route")
	held := reservedLocal(t, st, epoch, unread)
	step(unread.Session, "cmp-u", unread.Route, unread.Session, 6)
	for _, entry := range []string{`{session_id: "` + unread.Session + `"}`, `[1]`, `{"display_name":"no session"}`} {
		fencedExec(t, st, `UPDATE gateway_routing SET entry_json = ? WHERE session_key = ?`, entry, unread.Route)
		_, err := facet.CompressionAdoptable(ctx, held)
		refusedWith(t, err, fault.ReasonStorageUnavailable, "CompressionAdoptable over routing entry "+entry)
		_, err = facet.Restorable(ctx, held)
		refusedWith(t, err, fault.ReasonStorageUnavailable, "Restorable over routing entry "+entry)
		refusedWith(t, facet.AdoptCompression(ctx, epoch, unread.Session, held), fault.ReasonStorageUnavailable,
			"AdoptCompression over routing entry "+entry)
		if got := fencedText(t, st, `SELECT target_id FROM session_receipts WHERE session_id = ?`, unread.Session); got != unread.Session {
			t.Fatalf("refused adoption moved receipt to %s", got)
		}
	}
	fencedExec(t, st, `UPDATE gateway_routing SET entry_json = 'null' WHERE session_key = ?`, unread.Route)
	if adoptable, err := facet.CompressionAdoptable(ctx, held); err != nil || adoptable {
		t.Fatalf("CompressionAdoptable over null routing entry = %v, %v", adoptable, err)
	}
}

// No file in the store imports gateway, so local conversation identities, receipts, and lineages derive solely from the sessions
// host and its contracts (upstream test_runtime_storage_modules_import_without_loading_gateway).
func TestLocalStoreImportsNoGateway(t *testing.T) {
	t.Parallel()
	gateway := "github.com/lotekrelay/icebath/v2/internal/gateway"
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	files := token.NewFileSet()
	read := 0
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(files, name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parsing %s: %v", name, err)
		}
		read++
		for _, spec := range parsed.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				t.Fatalf("reading import in %s: %v", name, err)
			}
			if path == gateway || strings.HasPrefix(path, gateway+"/") {
				t.Errorf("%s imports %s", name, path)
			}
		}
	}
	if read == 0 || !slices.Contains(names, "local.go") {
		t.Fatalf("store files read = %v, missing local.go", names)
	}
}

// Resetting refuses over a registered or running worker just like over a started input, while a queued follower stays queued,
// and the parent's end timestamp uses the start clock and is never earlier than started_at or the call (upstream
// test_local_reset_refuses_over_live_compute_worker_but_not_a_queued_follower,
// test_local_reset_stamps_ended_at_on_the_same_float_clock_as_started_at).
func TestResetTargetWaitsForWorkersAndStampsTheEndAfterTheStart(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	for _, status := range []string{"registered", "running"} {
		binding := localBinding("req-worker-" + status)
		reservedLocal(t, st, epoch, binding)
		sid, child := binding.Session, "local-worker-child-"+status
		fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
			VALUES (?, ?, 'compute', ?, 0, ?, 'd')`, "worker-"+status, sid, int64(epoch), status)
		ledgerInsert(t, st, "follower-"+status, sid, "[]", "queued", "", int64(epoch), nil)
		refusedWith(t, facet.ResetTarget(ctx, epoch, sid, bindingEntry(child)), fault.ReasonSessionBusy, "reset over "+status+" worker")
		if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE id = ? OR (id = ? AND (ended_at IS NOT NULL OR runtime_generation <> 0))`,
			child, sid); n != 0 {
			t.Fatalf("reset over %s worker created child or ended parent", status)
		}
		fencedExec(t, st, `UPDATE worker_executions SET status = 'terminal' WHERE execution_id = ?`, "worker-"+status)
		before := now()
		if err := facet.ResetTarget(ctx, epoch, sid, bindingEntry(child)); err != nil {
			t.Fatalf("reset after %s worker ended: %v", status, err)
		}
		if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE id = ? AND ended_at >= started_at AND ended_at >= ? AND runtime_generation = 1`,
			sid, before); n != 1 {
			t.Fatalf("%s reset parent ended before start or call, or did not increment generation", status)
		}
		if got := fencedText(t, st, `SELECT status FROM admissions WHERE admission_id = ?`, "follower-"+status); got != "queued" {
			t.Fatalf("%s follower status = %s, want queued", status, got)
		}
	}
}
