package sessions

import (
	"database/sql"
	"encoding/json"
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
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// bindingEntry returns a routing entry for the session with ISO stamps and an origin whose chat is the session, as a local session's is
func bindingEntry(session string) map[string]any {
	return map[string]any{"session_id": session, "created_at": "2026-01-02T03:04:05+00:00", "updated_at": "2026-01-02T03:04:05+00:00",
		"origin": map[string]any{"chat_id": session, "user_id": "uid:7"}}
}

// localBinding returns a valid reservation of a new local session of the default profile under the request id
func localBinding(request string) authority.NewBinding {
	principal := authority.Principal("uid:7")
	session := authority.LocalID("default", principal, request)
	return authority.NewBinding{Profile: "default", Principal: principal, Request: request, Session: session, Route: "route:" + request,
		Entry: bindingEntry(session), Policy: map[string]any{"source": "tui", "request_json": `{"model":"model-a"}`, "model": "model-a",
			"cwd": "/work"}}
}

// reservedLocal reserves the binding and fails the test unless the call created it
func reservedLocal(t *testing.T, st *store, epoch authority.Epoch, binding authority.NewBinding) authority.Binding {
	t.Helper()
	reserved, err := bindings{st}.Reserve(t.Context(), epoch, binding, nil, nil)
	if err != nil || !reserved.Created {
		t.Fatalf("Reserve(%s) = %+v, %v", binding.Session, reserved, err)
	}
	return reserved.Binding
}

// adoptedBinding returns the reservation of the adoption arm for the row with the id: the row is the session, the adopted row and the
// whole lineage
func adoptedBinding(id string) authority.NewBinding {
	binding := localBinding("req-" + id)
	binding.Session, binding.Adopted, binding.Lineage = id, id, []string{id}
	binding.Entry = bindingEntry(id)
	return binding
}

// localDump renders every row of every table of the store, the rows of each table sorted, so two dumps are equal only when the store
// holds the same rows. A search index is read through the tables that keep it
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

// localRolledBack runs the call while a trigger refuses the statement that the event names, and fails the test unless the call failed
// and left every row of the store as it was. It then drops the trigger and fails the test unless the same call commits exactly one write
// that changes the store
func localRolledBack(t *testing.T, st *store, what, event string, call func() error) {
	t.Helper()
	fencedExec(t, st, `CREATE TRIGGER local_refused `+event+` BEGIN SELECT RAISE(ABORT, 'the write was refused for the test'); END`)
	before := localDump(t, st)
	if err := call(); err == nil {
		t.Fatalf("%s succeeded while the store refused %s", what, event)
	}
	if localDump(t, st) != before {
		t.Fatalf("%s left part of its write behind when the store refused %s", what, event)
	}
	fencedExec(t, st, `DROP TRIGGER local_refused`)
	writes := st.writes.Load()
	if err := call(); err != nil {
		t.Fatalf("%s after the refused one: %v", what, err)
	}
	if n := st.writes.Load() - writes; n != 1 {
		t.Fatalf("%s committed %d writes, want 1", what, n)
	}
	if localDump(t, st) == before {
		t.Fatalf("%s changed nothing", what)
	}
}

// A reservation publishes the row, the route and the receipt together; an exact retry replays the stored receipt, a retry with another
// route or request is invalid_params, the epoch comes before the replay, and a held route, a deleted id and a row without a receipt
// refuse without writing anything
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
		t.Fatalf("an exact retry = %+v, %v", replay, err)
	}
	_, err = facet.Reserve(t.Context(), epoch+100, binding, nil, nil)
	staleEpoch(t, err, "a stale epoch before the replay")
	moved := localBinding("req-1")
	moved.Route = "route:elsewhere"
	_, err = facet.Reserve(t.Context(), epoch, moved, nil, nil)
	refusedWith(t, err, fault.ReasonInvalidParams, "a retry on another route")
	asked := localBinding("req-1")
	asked.Policy["request_json"] = `{"model":"model-b"}`
	_, err = facet.Reserve(t.Context(), epoch, asked, nil, nil)
	refusedWith(t, err, fault.ReasonInvalidParams, "a retry with another request")
	held := localBinding("req-2")
	held.Route = binding.Route
	_, err = facet.Reserve(t.Context(), epoch, held, nil, nil)
	refusedWith(t, err, fault.ReasonAdmissionConflict, "a held route")
	gone := localBinding("req-3")
	fencedExec(t, st, `INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES (?, ?, 0)`, gone.Session, now())
	_, err = facet.Reserve(t.Context(), epoch, gone, nil, nil)
	refusedWith(t, err, fault.ReasonNotFound, "a deleted id")
	bare := localBinding("req-4")
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES (?, 'default', 'tui', 'tui', 1)`, bare.Session)
	_, err = facet.Reserve(t.Context(), epoch, bare, nil, nil)
	refusedWith(t, err, fault.ReasonStorageUnavailable, "a row without a receipt")
	frozen := localBinding("req-5")
	frozen.Policy["client_env_json"] = `{}`
	_, err = facet.Reserve(t.Context(), epoch, frozen, nil, nil)
	refusedWith(t, err, fault.ReasonInvalidParams, "a frozen client environment without the retry's own")
	if n := readCount(t, st, `SELECT COUNT(*) FROM session_receipts`); n != 1 {
		t.Fatalf("refused reservations left %d receipts, want 1", n)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE id IN (?, ?, ?)`, held.Session, gone.Session, frozen.Session); n != 0 {
		t.Fatalf("refused reservations left %d rows", n)
	}
	if ids, err := facet.LocalIDs(t.Context()); err != nil || !slices.Equal(ids, []string{binding.Session}) {
		t.Fatalf("LocalIDs = %v, %v", ids, err)
	}
}

// The reserved row carries the creating surface, the sender, the route, the chat id, a direct chat, the model and the cwd, with the start
// the entry stamps; the routing index keeps the entry whole as the binding gave it, and the receipt reads back as the call returned it,
// also through another opener of the file, whose own epoch then replays it. A creating surface that is empty leaves the policy source as
// the row's source, and the create request's row_cwd names the row's folder, an empty one none, and its project_id that is not blank the
// row's project (upstream test_reserve_publishes_session_route_and_receipt_together, test_a_source_that_is_no_surface_stores_no_created_source,
// test_row_cwd_follows_the_create_request, test_reservation_survives_reopen_and_replays, test_bindings_and_epochs_are_scope_isolated)
func TestReserveStoresTheRowTheRouteAndTheReceiptWhole(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	st, _ := openTestStore(t, dir)
	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	binding := localBinding("req-whole")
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
		t.Fatalf("the reserved receipt = %+v", stored)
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
		t.Fatal("the row and the route do not start at the time the entry stamps")
	}
	routed, err := jsonx.DecodeLoose([]byte(fencedText(t, st, `SELECT entry_json FROM gateway_routing WHERE scope = '' AND session_key = ?`,
		binding.Route)))
	if err != nil || !jsonx.Equal(routed, binding.Entry) {
		t.Fatalf("the routing index keeps %v, %v, want the entry whole", routed, err)
	}
	if read, err := facet.Receipt(ctx, binding.Session); err != nil || !sameReceipt(read, stored) {
		t.Fatalf("Receipt = %+v, %v", read, err)
	}
	other, _ := openTestStore(t, dir)
	if read, err := (bindings{other}).Receipt(ctx, binding.Session); err != nil || !sameReceipt(read, stored) {
		t.Fatalf("Receipt through another opener = %+v, %v", read, err)
	}
	theirs := begunEpoch(t, other, "other")
	if again, err := (bindings{other}).Reserve(ctx, theirs, binding, nil, nil); err != nil || again.Created || !sameReceipt(again.Binding, stored) {
		t.Fatalf("the replay through another opener = %+v, %v", again, err)
	}

	for n, c := range []struct{ policy, created, source string }{{"local", "", "local"}, {"local", "cli", "cli"}, {"tui", "", "tui"}} {
		labelled := localBinding(fmt.Sprintf("req-source-%d", n))
		labelled.Policy["source"], labelled.CreatedSource = c.policy, c.created
		reservedLocal(t, st, epoch, labelled)
		if got := fencedText(t, st, `SELECT source || '|' || surface FROM sessions WHERE id = ?`, labelled.Session); got != c.source+"|"+c.policy {
			t.Errorf("a policy source %q created by %q stores %q, want %q", c.policy, c.created, got, c.source+"|"+c.policy)
		}
	}
	for n, c := range []struct{ request, want string }{
		{`{"row_cwd":"/rows","project_id":"p-1"}`, "/rows|p-1"},
		{`{"row_cwd":"","project_id":"  "}`, "none|none"},
		{`{"row_cwd":7,"project_id":5}`, "/work|none"},
		{`[1]`, "/work|none"},
	} {
		filed := localBinding(fmt.Sprintf("req-cwd-%d", n))
		filed.Policy["request_json"] = c.request
		reservedLocal(t, st, epoch, filed)
		if got := fencedText(t, st, `SELECT COALESCE(cwd, 'none') || '|' || COALESCE(project_id, 'none') FROM sessions WHERE id = ?`,
			filed.Session); got != c.want {
			t.Errorf("the create request %s files the row as %q, want %q", c.request, got, c.want)
		}
	}
}

// The epoch is checked before anything is stored, and a value that encodes as no JSON before the epoch; a stored receipt replays only for
// the same profile, sender, request id, session and route with the same create retry, judged by the request as the client sent it and by
// the client environment under the frozen rules, while the first writer's receipt stays; a receipt that does not read refuses its reads
// and its replay as storage_unavailable, and so does a session without a receipt (upstream test_reserve_is_fenced_fail_closed_on_epoch,
// test_epoch_precedes_replay, test_unencodable_payload_is_invalid_params_even_with_a_stale_epoch,
// test_identity_or_request_mismatch_under_the_same_id_is_invalid_params, test_retry_matches_the_request_as_the_client_sent_it,
// test_client_env_retry_is_judged_by_the_frozen_rules, test_corrupt_stored_receipt_is_storage_unavailable,
// test_receipt_is_storage_unavailable_without_a_receipt)
func TestReserveJudgesARetryByItsIdentityAndItsFrozenRequest(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	facet := bindings{st}
	earlier := begunEpoch(t, st, "local")
	epoch := begunEpoch(t, st, "local again")
	for _, stale := range []authority.Epoch{0, earlier, epoch + 100} {
		_, err := facet.Reserve(ctx, stale, localBinding("req-1"), nil, nil)
		staleEpoch(t, err, "a reservation under epoch "+stale.String())
	}
	_, err := facet.Receipt(ctx, localBinding("req-1").Session)
	refusedWith(t, err, fault.ReasonStorageUnavailable, "the receipt of a reservation the fence refused")
	poisoned := localBinding("req-nan")
	poisoned.Policy["budget"] = math.NaN()
	_, err = facet.Reserve(ctx, 0, poisoned, nil, nil)
	refusedWith(t, err, fault.ReasonInvalidParams, "a policy with a value that encodes as no JSON, under no epoch")

	first := localBinding("req-1")
	first.Policy["request_json"] = `{"kind":"launch","n":1}`
	receipt := reservedLocal(t, st, epoch, first)
	for what, change := range map[string]func(*authority.NewBinding){
		"another route":      func(b *authority.NewBinding) { b.Route = "route:other" },
		"another sender":     func(b *authority.NewBinding) { b.Principal = "uid:8" },
		"another request id": func(b *authority.NewBinding) { b.Request = "req-2" },
		"another profile":    func(b *authority.NewBinding) { b.Profile = "work" },
		"another request":    func(b *authority.NewBinding) { b.Policy["request_json"] = `{"kind":"launch","n":2}` },
	} {
		changed := localBinding("req-1")
		changed.Policy["request_json"] = first.Policy["request_json"]
		change(&changed)
		_, err := facet.Reserve(ctx, epoch, changed, nil, nil)
		refusedWith(t, err, fault.ReasonInvalidParams, "a retry with "+what)
	}
	if stored, err := facet.Receipt(ctx, first.Session); err != nil || !sameReceipt(stored, receipt) {
		t.Fatalf("the first writer's receipt became %+v, %v", stored, err)
	}

	sent := localBinding("req-sent")
	sent.Policy["request_json"] = `{"model":"model-a","model_requested":"alias-a","base_url":"https://a.example","desktop_local":true}`
	saved := reservedLocal(t, st, epoch, sent)
	retry := localBinding("req-sent")
	retry.Policy["request_json"] = `{"model":"model-b","model_requested":"alias-a","base_url":"https://b.example"}`
	if again, err := facet.Reserve(ctx, epoch, retry, nil, nil); err != nil || again.Created || !sameReceipt(again.Binding, saved) {
		t.Fatalf("a retry of the request as the client sent it = %+v, %v, want the replay", again, err)
	}

	frozen := localBinding("req-env")
	frozen.Policy["client_env_json"] = `{"PATH":"/bin"}`
	frozen.Policy["client_env_rules_json"] = `{"behaviour":[],"names":["PATH"],"prefixes":[],"secret":["TOKEN"]}`
	_, err = facet.Reserve(ctx, 0, frozen, nil, nil)
	refusedWith(t, err, fault.ReasonInvalidParams, "a frozen client environment without the retry's own, under no epoch")
	if made, err := facet.Reserve(ctx, epoch, frozen, map[string]any{"client_env": map[string]any{"PATH": "/bin"}}, nil); err != nil ||
		!made.Created {
		t.Fatalf("the reservation with its client environment = %+v, %v", made, err)
	}
	kept := map[string]any{"client_env": map[string]any{"PATH": "/bin", "API_TOKEN": "dropped", "OTHER": "dropped"}}
	if again, err := facet.Reserve(ctx, epoch, frozen, kept, nil); err != nil || again.Created {
		t.Fatalf("a retry whose extra variables the frozen rules drop = %+v, %v, want the replay", again, err)
	}
	for what, request := range map[string]map[string]any{
		"another value":               {"client_env": map[string]any{"PATH": "/usr/bin"}},
		"no client environment":       {},
		"a client environment no map": {"client_env": []any{"PATH"}},
	} {
		_, err := facet.Reserve(ctx, epoch, frozen, request, nil)
		refusedWith(t, err, fault.ReasonInvalidParams, "a retry with "+what)
	}

	for n, column := range []string{"entry_json", "policy_json"} {
		corrupt := localBinding(fmt.Sprintf("req-corrupt-%d", n))
		reservedLocal(t, st, epoch, corrupt)
		fencedExec(t, st, `UPDATE session_receipts SET `+column+` = ? WHERE session_id = ?`, []string{"{not json", "[1, 2]"}[n], corrupt.Session)
		_, err := facet.Receipt(ctx, corrupt.Session)
		refusedWith(t, err, fault.ReasonStorageUnavailable, "the receipt with a broken "+column)
		_, err = facet.Reserve(ctx, epoch, corrupt, nil, nil)
		refusedWith(t, err, fault.ReasonStorageUnavailable, "the replay over a broken "+column)
	}
	_, err = facet.Receipt(ctx, "local-absent")
	refusedWith(t, err, fault.ReasonStorageUnavailable, "the receipt of a session the store does not have")
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('plain-row', 'default', 'tui', 'tui', 1)`)
	_, err = facet.Receipt(ctx, "plain-row")
	refusedWith(t, err, fault.ReasonStorageUnavailable, "the receipt of a session made without one")
}

// A reset makes the child from the parent with the policy's settings, ends the parent as a reset with its conversation generation moved
// forward, moves the receipt, its segments and its route to the child, and moves the creation id's generation and revision forward. The
// lineage reads follow it, and live work on the conversation refuses the next reset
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
		t.Fatalf("the moved receipt = %+v, %v", stored, err)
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
		t.Fatalf("HasHistory of the reset parent = %v, %v", had, err)
	}
	if had, err := facet.HasHistory(t.Context(), child); err != nil || had {
		t.Fatalf("HasHistory of a fresh child = %v, %v", had, err)
	}
	refusedWith(t, facet.ResetTarget(t.Context(), epoch, owner, bindingEntry("local-child-2")), fault.ReasonAdmissionConflict,
		"a reset of a segment the conversation moved past")
	fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
		VALUES ('w1', ?, 'compute', ?, 1, 'running', 'd')`, child, int64(epoch))
	refusedWith(t, facet.ResetTarget(t.Context(), epoch, child, bindingEntry("local-child-2")), fault.ReasonSessionBusy, "running work")
	fencedExec(t, st, `UPDATE worker_executions SET status = 'unknown' WHERE execution_id = 'w1'`)
	refusedWith(t, facet.ResetTarget(t.Context(), epoch, child, bindingEntry("local-child-2")), fault.ReasonUnknownExecution,
		"work of unknown outcome")
	if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE id = 'local-child-2'`); n != 0 {
		t.Fatal("a refused reset wrote its child")
	}
}

// The reset child takes the policy's source as its surface, the policy's model and cwd, the parent's route, tools and whole billing
// route, and this process as its owner and creator; it starts a conversation of its own, so it carries neither the parent's pin, its
// archive flag nor its project. A queued input on the conversation lets the reset through and stays queued, a started one refuses it,
// and a missing parent, a parent that compression ended, a parent whose chat has no receipt, an entry without a session id and a child
// id that is taken each refuse (upstream reset_local_target, _publish_child_session_row,
// test_target_advance_allows_queued_follower_and_refuses_started_head)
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
		t.Fatalf("a reset with a queued follower: %v", err)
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
	if got := fencedText(t, st, `SELECT COALESCE(project_id, 'none') || '|' || pinned || '|' || archived FROM sessions WHERE id = ?`,
		child); got != "none|0|0" {
		t.Errorf("the reset child carries the project, pin and archive flag %q, want none of them", got)
	}
	if got := fencedText(t, st, `SELECT owner || '|' || end_reason FROM sessions WHERE id = ?`, owner); got != "|"+sessions.EndReset {
		t.Fatalf("the reset parent = %q", got)
	}
	if got := fencedText(t, st, `SELECT status FROM admissions WHERE admission_id = 'queued-follower'`); got != "queued" {
		t.Fatalf("the queued follower is %s", got)
	}
	ledgerInsert(t, st, "started-head", owner, "[]", "started", "", int64(epoch), 1)
	refusedWith(t, facet.ResetTarget(ctx, epoch, child, bindingEntry("local-child-next")), fault.ReasonSessionBusy, "a started input")
	fencedExec(t, st, `UPDATE admissions SET status = 'terminal', outcome = 'completed' WHERE admission_id = 'started-head'`)
	refusedWith(t, facet.ResetTarget(ctx, epoch, "local-missing", bindingEntry("local-child-next")), fault.ReasonAdmissionConflict,
		"a missing parent")
	refusedWith(t, facet.ResetTarget(ctx, epoch, child, map[string]any{"created_at": "2026-01-02T03:04:05+00:00"}),
		fault.ReasonInvalidParams, "an entry without a session id")
	refusedWith(t, facet.ResetTarget(ctx, epoch, child, bindingEntry(owner)), fault.ReasonAdmissionConflict, "a child id that is taken")
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('plain-parent', 'default', 'tui', 'tui', 1)`)
	refusedWith(t, facet.ResetTarget(ctx, epoch, "plain-parent", bindingEntry("local-child-next")), fault.ReasonStorageUnavailable,
		"a parent whose chat has no receipt")
	fencedExec(t, st, `UPDATE sessions SET ended_at = 9, end_reason = ? WHERE id = 'plain-parent'`, sessions.EndCompression)
	refusedWith(t, facet.ResetTarget(ctx, epoch, "plain-parent", bindingEntry("local-child-next")), fault.ReasonAdmissionConflict,
		"a parent that compression ended")
	if err := facet.ResetTarget(ctx, epoch, child, bindingEntry("local-child-next")); err != nil {
		t.Fatalf("the reset after the refusals: %v", err)
	}
	if stored, err := facet.Receipt(ctx, owner); err != nil || !slices.Equal(stored.Lineage, []string{owner, child, "local-child-next"}) {
		t.Fatalf("the receipt after two resets = %+v, %v", stored, err)
	}
}

// An idle end stamps the open target only while no input waits on the conversation and no worker runs on either id, and a missing target
// answers no row stamped whatever the reason (upstream test_end_idle_stamps_only_an_idle_open_target)
func TestEndIdleEndsOnlyAnIdleTarget(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	binding := localBinding("req-1")
	reservedLocal(t, st, epoch, binding)
	session := binding.Session
	if n, err := facet.EndIdle(t.Context(), epoch, session, "local-missing", "x"); err != nil || n != 0 {
		t.Fatalf("EndIdle of a missing target for any reason = %d, %v", n, err)
	}
	fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
		VALUES ('w1', ?, 'compute', ?, 0, 'registered', 'd')`, session, int64(epoch))
	if n, err := facet.EndIdle(t.Context(), epoch, session, session, sessions.EndIdle); err != nil || n != 0 {
		t.Fatalf("EndIdle with a live worker = %d, %v", n, err)
	}
	fencedExec(t, st, `UPDATE worker_executions SET status = 'terminal' WHERE execution_id = 'w1'`)
	ledgerInsert(t, st, "waiting", session, "[]", "queued", "", int64(epoch), nil)
	if n, err := facet.EndIdle(t.Context(), epoch, session, session, sessions.EndIdle); err != nil || n != 0 {
		t.Fatalf("EndIdle with a queued input = %d, %v", n, err)
	}
	fencedExec(t, st, `UPDATE admissions SET status = 'terminal', outcome = 'completed' WHERE admission_id = 'waiting'`)
	_, err := facet.EndIdle(t.Context(), epoch+100, session, session, sessions.EndIdle)
	staleEpoch(t, err, "a stale epoch")
	if n, err := facet.EndIdle(t.Context(), epoch, session, "local-missing", sessions.EndIdle); err != nil || n != 0 {
		t.Fatalf("EndIdle of a missing target = %d, %v", n, err)
	}
	if n, err := facet.EndIdle(t.Context(), epoch, session, session, sessions.EndIdle); err != nil || n != 1 {
		t.Fatalf("EndIdle of an idle target = %d, %v", n, err)
	}
	if n, err := facet.EndIdle(t.Context(), epoch, session, session, sessions.EndIdle); err != nil || n != 0 {
		t.Fatalf("EndIdle of an ended target = %d, %v", n, err)
	}
	if got := fencedText(t, st, `SELECT end_reason FROM sessions WHERE id = ?`, session); got != sessions.EndIdle {
		t.Fatalf("end_reason = %q", got)
	}
}

// The adoption arm binds unrouted local history of the profile to a new receipt with an adoption binding, refuses a row of another label
// and history bound to another owner, and the adopted receipt validates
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
	refusedWith(t, err, fault.ReasonNotFound, "a row of a chat label")
	_, err = facet.Reserve(t.Context(), epoch, adoptedBinding("old-bound"), nil, nil)
	refusedWith(t, err, fault.ReasonPermissionDenied, "history bound to another owner")
	_, err = facet.Reserve(t.Context(), epoch, adoptedBinding("old-missing"), nil, nil)
	refusedWith(t, err, fault.ReasonNotFound, "a missing row")
	receipt := reservedLocal(t, st, epoch, adoptedBinding("old-cli"))
	if receipt.Adopted != "old-cli" {
		t.Fatalf("the adopted receipt = %+v", receipt)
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
		t.Fatalf("ValidateLineage of the adopted receipt = %q, %v", tip, err)
	}
	forged := receipt
	forged.Profile = "work"
	if _, err := facet.ValidateLineage(t.Context(), forged); err == nil {
		t.Fatal("a receipt that its adoption binding does not name validated")
	}
	if marks, err := facet.Marks(t.Context(), "old-cli", ""); err != nil || !marks.Receipt || !marks.Adopted || marks.Owner != "" {
		t.Fatalf("Marks of the adopted id = %+v, %v", marks, err)
	}
	if scan, err := facet.AdoptionScan(t.Context()); err != nil || !scan.Bound["old-cli"] {
		t.Fatalf("AdoptionScan after = %+v, %v", scan, err)
	}
}

// The adoption arm refuses in its order: an adopted id that is not the session id, a missing row, a row with a label that is no local
// surface, a user stamp of another owner, a routed row and a row of another profile; a row a summary continued; a row with an input
// waiting; a row whose turn lease is live, which the transcript guard refuses before the arm's own lease check; and a row adopted already.
// A user stamp of the sender itself and a history-control binding naming the sender adopt, and each refusal leaves the row unrouted
// (upstream test_legacy_arm_refusals, test_legacy_arm_binds_an_unrouted_local_row, validate_legacy_row, bind_legacy_target)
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
	refusedWith(t, err, fault.ReasonStorageUnavailable, "an adopted id that is not the session id")
	_, err = facet.Reserve(ctx, epoch, adoptedBinding("old-missing"), nil, nil)
	refusedWith(t, err, fault.ReasonNotFound, "a missing row")
	for _, c := range []struct{ id, profile, surface, user, key, what string }{
		{"old-api", "default", authority.APISource, "", "", "a row of the API server"},
		{"old-foreign", "default", "cli", "uid:9", "", "a row another owner stamped"},
		{"old-routed", "default", "cli", "", "route:held", "a routed row"},
		{"old-work", "work", "cli", "", "", "a row of another profile"},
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
	refusedWith(t, err, fault.ReasonAdmissionConflict, "a row a summary continued")
	row("old-busy", "default", "cli", "", "")
	ledgerInsert(t, st, "old-busy-input", "old-busy", "[]", "queued", "", int64(epoch), nil)
	_, err = facet.Reserve(ctx, epoch, adoptedBinding("old-busy"), nil, nil)
	refusedWith(t, err, fault.ReasonSessionBusy, "a row with an input waiting")
	row("old-taken", "default", "cli", "", "")
	fencedExec(t, st, `INSERT INTO state_meta (key, value) VALUES (?, NULL)`, adoptedPrefix+"old-taken")
	_, err = facet.Reserve(ctx, epoch, adoptedBinding("old-taken"), nil, nil)
	refusedWith(t, err, fault.ReasonStorageUnavailable, "a row adopted already")
	fencedExec(t, st, `INSERT INTO session_turn_leases (conversation_id, holder, acquired_at, expires_at) VALUES ('old-2', ?, ?, ?)`,
		authority.LeaseHolder(st.self(), "turn"), now(), now()+300)
	if _, err := facet.Reserve(ctx, epoch, adoptedBinding("old-2"), nil, nil); !errors.Is(err, fault.ErrTurnLeaseLost) {
		t.Fatalf("the adoption of a row with a live turn lease = %v, want the lost turn lease", err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE session_key IS NOT NULL AND id <> 'old-routed'`); n != 0 {
		t.Fatalf("refused adoptions routed %d rows", n)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM session_receipts`); n != 0 {
		t.Fatalf("refused adoptions left %d receipts", n)
	}
	fencedExec(t, st, `DELETE FROM session_turn_leases WHERE conversation_id = 'old-2'`)
	if made, err := facet.Reserve(ctx, epoch, adoptedBinding("old-2"), nil, nil); err != nil || !made.Created ||
		!slices.Equal(made.Binding.Lineage, []string{"old-2"}) || made.Binding.Adopted != "old-2" {
		t.Fatalf("the adoption after the lease went = %+v, %v", made, err)
	}
	row("old-mine", "default", "cli", "uid:7", "")
	reservedLocal(t, st, epoch, adoptedBinding("old-mine"))
	row("old-controlled", "default", "acp", "", "")
	fencedExec(t, st, `INSERT INTO history_controls (session_id, binding) VALUES ('old-controlled', ?)`, authority.ControlBinding("default", "uid:7"))
	reservedLocal(t, st, epoch, adoptedBinding("old-controlled"))
}

// A receipt is valid only from its root: an adopted receipt must name its creation id as the adopted row and find the adoption binding
// stored for exactly its creation id, profile, sender and row, and any other receipt's creation id must be LocalID of its profile,
// sender and request id. Each hop after a reset must carry the marker naming the session the reset ended (upstream legacy_lineage_root,
// validate_local_lineage)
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
			t.Fatalf("ValidateLineage of %s: %v", what, err)
		}
	}
	broken := func(receipt authority.Binding, what string) {
		t.Helper()
		_, err := facet.ValidateLineage(ctx, receipt)
		refusedWith(t, err, fault.ReasonStorageUnavailable, what)
		if refusal, _ := fault.Refused(err); refusal.Field != "lineage" {
			t.Fatalf("%s refused the field %q, want lineage", what, refusal.Field)
		}
	}
	valid(adopted, "an adopted receipt")
	other := adopted
	other.Adopted = "old-elsewhere"
	broken(other, "an adopted receipt whose adopted row is not its creation id")
	stray := adopted
	stray.Principal = "uid:8"
	broken(stray, "an adopted receipt of another sender")
	record := fencedText(t, st, `SELECT value FROM state_meta WHERE key = ?`, adoptedPrefix+"old-root")
	fencedExec(t, st, `UPDATE state_meta SET value = 'not json' WHERE key = ?`, adoptedPrefix+"old-root")
	broken(adopted, "an adopted receipt whose binding does not read")
	fencedExec(t, st, `DELETE FROM state_meta WHERE key = ?`, adoptedPrefix+"old-root")
	broken(adopted, "an adopted receipt without its binding")
	fencedExec(t, st, `INSERT INTO state_meta (key, value) VALUES (?, ?)`, adoptedPrefix+"old-root", record)
	valid(adopted, "an adopted receipt with its binding put back")

	binding := localBinding("req-root")
	local := reservedLocal(t, st, epoch, binding)
	forged := local
	forged.Request = "req-other"
	broken(forged, "a receipt whose creation id is not its LocalID")
	if err := facet.ResetTarget(ctx, epoch, binding.Session, bindingEntry("local-root-child")); err != nil {
		t.Fatal(err)
	}
	moved, err := facet.Receipt(ctx, binding.Session)
	if err != nil {
		t.Fatal(err)
	}
	valid(moved, "a receipt a reset moved")
	marker := fencedText(t, st, `SELECT model_config FROM sessions WHERE id = 'local-root-child'`)
	for what, config := range map[string]any{
		"a reset hop without settings":                     nil,
		"a reset hop whose settings carry no marker":       `{"other":1}`,
		"a reset hop whose marker names another session":   `{"` + resetMarker + `":"someone-else"}`,
		"a reset hop whose settings do not read as object": `[1]`,
	} {
		fencedExec(t, st, `UPDATE sessions SET model_config = ? WHERE id = 'local-root-child'`, config)
		broken(moved, what)
	}
	fencedExec(t, st, `UPDATE sessions SET model_config = ? WHERE id = 'local-root-child'`, marker)
	valid(moved, "a reset hop with its marker put back")
}

// A summary's continuation takes the receipt forward in the write that published it: the receipt and the route move to the continuation
// with the lineage grown by it, both taking the route's own entry when the entry given is nil or empty, and the creation id's revision
// moves forward. A parent without a chat id and a chat id that no local identity or adoption binding claims move nothing, a local chat id or
// an adopted one without its receipt is storage_unavailable, a receipt that does not target the parent is storage_unavailable, and a
// route that moved on is admission_conflict (upstream advance_local_target, _commit_local_target, publish_compression_child)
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
		fencedExec(t, st, `UPDATE gateway_routing SET entry_json = json_set(entry_json, '$.display_name', 'Kept') WHERE session_key = ?`,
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
			t.Fatalf("the advanced receipt = %+v, %v", receipt, err)
		}
		if !jsonx.Equal(receipt.Entry["display_name"], "Kept") {
			t.Fatalf("the advanced receipt did not take the route's entry: %v", receipt.Entry)
		}
		if tip, err := facet.ValidateLineage(ctx, receipt); err != nil || tip != continuation {
			t.Fatalf("ValidateLineage of the advanced receipt = %q, %v", tip, err)
		}
		if got := fencedText(t, st, `SELECT json_extract(entry_json, '$.session_id') || '|' || json_extract(entry_json, '$.display_name')
			FROM gateway_routing WHERE session_key = ?`, binding.Route); got != continuation+"|Kept" {
			t.Fatalf("the advanced route holds %q", got)
		}
		if got := fencedText(t, st, `SELECT runtime_revision FROM sessions WHERE id = ?`, binding.Session); got != "1" {
			t.Fatalf("the creation id's revision is %s, want 1", got)
		}
	}

	first := summarized("req-advance", "cont-advance")
	// A routing entry that does not read as JSON, such as the JSON5 that the routing index takes, that is no object or that names no
	// session is no answer about the parent, while a null one is no entry at all (upstream advance_local_target, _routed_entry)
	routedText := fencedText(t, st, `SELECT entry_json FROM gateway_routing WHERE session_key = ?`, first.Route)
	for _, entry := range []string{`{session_id: "` + first.Session + `"}`, `"text"`, `[1]`, `{"display_name":"Kept"}`} {
		fencedExec(t, st, `UPDATE gateway_routing SET entry_json = ? WHERE session_key = ?`, entry, first.Route)
		refusedWith(t, advance(first.Session, "cont-advance", nil), fault.ReasonStorageUnavailable, "a routing entry "+entry)
	}
	fencedExec(t, st, `UPDATE gateway_routing SET entry_json = 'null' WHERE session_key = ?`, first.Route)
	refusedWith(t, advance(first.Session, "cont-advance", nil), fault.ReasonAdmissionConflict, "a null routing entry")
	fencedExec(t, st, `UPDATE gateway_routing SET entry_json = ? WHERE session_key = ?`, routedText, first.Route)
	fencedExec(t, st, `UPDATE gateway_routing SET entry_json = json_set(entry_json, '$.session_id', 'elsewhere') WHERE session_key = ?`,
		first.Route)
	refusedWith(t, advance(first.Session, "cont-advance", nil), fault.ReasonAdmissionConflict, "a route that moved on")
	fencedExec(t, st, `UPDATE gateway_routing SET entry_json = json_set(entry_json, '$.session_id', ?) WHERE session_key = ?`, first.Session,
		first.Route)
	refusedWith(t, advance("cont-advance", "cont-further", nil), fault.ReasonStorageUnavailable, "a receipt that does not target the parent")
	for _, c := range []struct{ id, chat string }{{"seg-none", ""}, {"seg-chat", "tg-chat"}} {
		fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, chat_id, started_at) VALUES (?, 'default', 'tui', 'tui',
			NULLIF(?, ''), 1)`, c.id, c.chat)
		if err := advance(c.id, "cont-none", nil); err != nil {
			t.Fatalf("the advance of %s, whose chat no receipt claims: %v", c.id, err)
		}
	}
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, chat_id, started_at) VALUES ('seg-local', 'default', 'tui', 'tui',
		'local-gone', 1)`)
	refusedWith(t, advance("seg-local", "cont-none", nil), fault.ReasonStorageUnavailable, "a local chat id without its receipt")
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, chat_id, started_at) VALUES ('seg-adopted', 'default', 'tui', 'tui',
		'adopted-gone', 1)`)
	fencedExec(t, st, `INSERT INTO state_meta (key, value) VALUES (?, '{}')`, adoptedPrefix+"adopted-gone")
	refusedWith(t, advance("seg-adopted", "cont-none", nil), fault.ReasonStorageUnavailable, "an adopted chat id without its receipt")
	if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE runtime_revision <> 0`); n != 0 {
		t.Fatalf("refused advances moved %d revisions", n)
	}
	if err := advance(first.Session, "cont-advance", nil); err != nil {
		t.Fatalf("the advance to the continuation: %v", err)
	}
	moved(first, "cont-advance")

	second := summarized("req-advance-empty", "cont-empty")
	if err := advance(second.Session, "cont-empty", map[string]any{}); err != nil {
		t.Fatalf("the advance with an empty entry: %v", err)
	}
	moved(second, "cont-empty")
}

// Compression steps that a writer without the receipt published past its tip are adoptable while they carry the receipt's route,
// creation id and sender and the route still targets the tip; the adoption moves the receipt and its route once, and the route keeps
// what its own entry holds with the last step as its session (upstream adopt_untracked_compression, _commit_local_target)
func TestAdoptCompressionAppendsUntrackedSteps(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	binding := localBinding("req-1")
	receipt := reservedLocal(t, st, epoch, binding)
	owner := binding.Session
	if adoptable, err := facet.CompressionAdoptable(t.Context(), receipt); err != nil || adoptable {
		t.Fatalf("CompressionAdoptable without a step = %v, %v", adoptable, err)
	}
	fencedExec(t, st, `UPDATE gateway_routing SET entry_json = json_set(entry_json, '$.display_name', 'Kept') WHERE session_key = ?`,
		binding.Route)
	fencedExec(t, st, `UPDATE sessions SET ended_at = 2, end_reason = ? WHERE id = ?`, sessions.EndCompression, owner)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, relation, parent_session_id, conversation_id, session_key, chat_id, user_id,
		started_at) VALUES ('cont-1', 'default', 'tui', 'tui', ?, ?, ?, ?, ?, 'uid:7', 3)`, sessions.RelationContinuation, owner, owner, binding.Route, owner)
	if adoptable, err := facet.CompressionAdoptable(t.Context(), receipt); err != nil || !adoptable {
		t.Fatalf("CompressionAdoptable with a step = %v, %v", adoptable, err)
	}
	restorable, err := facet.Restorable(t.Context(), receipt)
	if err != nil || restorable.Target() != "cont-1" || !slices.Equal(restorable.Lineage, []string{owner, "cont-1"}) {
		t.Fatalf("Restorable = %+v, %v", restorable, err)
	}
	if _, err := facet.ValidateLineage(t.Context(), receipt); err == nil {
		t.Fatal("a receipt behind an untracked step validated")
	}
	stale := receipt
	stale.Route = "route:other"
	if err := facet.AdoptCompression(t.Context(), epoch, owner, stale); err != nil {
		t.Fatal(err)
	}
	if got := fencedText(t, st, `SELECT target_id FROM session_receipts WHERE session_id = ?`, owner); got != owner {
		t.Fatalf("an adoption for a receipt that is no longer expected moved it to %q", got)
	}
	if err := facet.AdoptCompression(t.Context(), epoch, owner, receipt); err != nil {
		t.Fatalf("AdoptCompression: %v", err)
	}
	moved, err := facet.Receipt(t.Context(), owner)
	if err != nil || moved.Target() != "cont-1" || !slices.Equal(moved.Lineage, []string{owner, "cont-1"}) {
		t.Fatalf("the adopted receipt = %+v, %v", moved, err)
	}
	if _, found := moved.Entry["display_name"]; found {
		t.Fatalf("the adopted receipt took the route's own fields: %v", moved.Entry)
	}
	if got := fencedText(t, st, `SELECT json_extract(entry_json, '$.session_id') || '|' || json_extract(entry_json, '$.display_name')
		FROM gateway_routing WHERE session_key = ?`, binding.Route); got != "cont-1|Kept" {
		t.Fatalf("the route holds %q, want the continuation with its own fields kept", got)
	}
	if err := facet.AdoptCompression(t.Context(), epoch, owner, receipt); err != nil {
		t.Fatal(err)
	}
	if got := fencedText(t, st, `SELECT runtime_revision FROM sessions WHERE id = ?`, owner); got != "1" {
		t.Fatalf("a second adoption moved the revision to %s", got)
	}
}

// Every local write is one transaction: when the store refuses the last statement of the write, nothing of it stays, and the same call
// then commits exactly one write. A reservation is refused between the row and the route, between the route and the receipt and after
// the receipt, and its retry is created once; the adoption arm is refused at the last segment of its lineage, a reset at the creation
// id's turn generation, an adoption of compression steps at the creation id's revision, an idle end at the conversation generation and a
// hand-off release at the receipt it deletes (upstream test_reserve_is_one_write, test_reserve_crash_windows_publish_nothing_then_retry_exactly_once,
// test_reserve_legacy_arm_is_one_write, test_adopt_untracked_compression_is_one_write, test_reset_target_is_one_write,
// test_end_idle_is_one_write, test_release_handed_off_receipts_is_one_write)
func TestLocalWritesRollBackWhole(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	for n, event := range []string{"BEFORE INSERT ON gateway_routing", "BEFORE INSERT ON session_receipts", "AFTER INSERT ON session_receipts"} {
		binding := localBinding(fmt.Sprintf("req-window-%d", n))
		localRolledBack(t, st, "a reservation", event, func() error {
			_, err := facet.Reserve(ctx, epoch, binding, nil, nil)
			return err
		})
		if replay, err := facet.Reserve(ctx, epoch, binding, nil, nil); err != nil || replay.Created {
			t.Fatalf("the retry after the reservation = %+v, %v, want the replay", replay, err)
		}
	}

	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('old-cli', 'default', 'cli', 'cli', 1)`)
	localRolledBack(t, st, "the adoption arm", "BEFORE INSERT ON session_receipt_segments", func() error {
		_, err := facet.Reserve(ctx, epoch, adoptedBinding("old-cli"), nil, nil)
		return err
	})

	reset := localBinding("req-reset")
	reservedLocal(t, st, epoch, reset)
	localRolledBack(t, st, "a reset", "BEFORE UPDATE OF runtime_generation ON sessions", func() error {
		return facet.ResetTarget(ctx, epoch, reset.Session, bindingEntry("local-reset-child"))
	})

	compressed := localBinding("req-compressed")
	receipt := reservedLocal(t, st, epoch, compressed)
	fencedExec(t, st, `UPDATE sessions SET ended_at = 2, end_reason = ? WHERE id = ?`, sessions.EndCompression, compressed.Session)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, relation, parent_session_id, conversation_id, session_key, chat_id,
		user_id, started_at) VALUES ('cont-rolled', 'default', 'tui', 'tui', ?, ?, ?, ?, ?, 'uid:7', 3)`, sessions.RelationContinuation,
		compressed.Session, compressed.Session, compressed.Route, compressed.Session)
	localRolledBack(t, st, "an adoption of compression steps", "BEFORE UPDATE OF runtime_revision ON sessions", func() error {
		return facet.AdoptCompression(ctx, epoch, compressed.Session, receipt)
	})

	idle := localBinding("req-idle")
	reservedLocal(t, st, epoch, idle)
	localRolledBack(t, st, "an idle end", "BEFORE INSERT ON conversation_generations", func() error {
		_, err := facet.EndIdle(ctx, epoch, idle.Session, idle.Session, sessions.EndIdle)
		return err
	})

	handed := localBinding("req-handed")
	reservedLocal(t, st, epoch, handed)
	if err := facet.ResetTarget(ctx, epoch, handed.Session, bindingEntry("local-handed-child")); err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `UPDATE sessions SET session_key = 'tg:7', surface = 'telegram', chat_id = '7' WHERE id = 'local-handed-child'`)
	localRolledBack(t, st, "a hand-off release", "BEFORE DELETE ON session_receipts", func() error {
		_, err := facet.ReleaseHandedOff(ctx, epoch, []string{"telegram"})
		return err
	})
	if got := fencedText(t, st, `SELECT session_key FROM sessions WHERE id = ?`, handed.Session); got != "tg:7" {
		t.Fatalf("the released conversation's first segment is on %q, want the lane", got)
	}
}

// The reads answer from the receipts in one read each: a session without a receipt hands off from its own compression tip, boot restores
// a receipt whose target is open or ended by compression and one whose ended target still has an input or a viewer close waiting, the
// lineages skip one that does not read as a list and drop its items that are not text, the adoption scan lists the local labels by start
// time and id, and a session has history when it holds a message, an input, a worker execution or a child (upstream handoff_head,
// local_receipt_ids, local_lineages, legacy_adoption_scan, binding_marks, target_has_history)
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
			t.Fatalf("HandoffHead(%s) = %q, %q, %v, want no owner and %s", session, owner, head, err, want)
		}
	}
	if marks, err := facet.Marks(ctx, "scan-a", "scan-a"); err != nil || marks != (authority.Marks{}) {
		t.Fatalf("Marks of a session without a receipt = %+v, %v", marks, err)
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

// localRefusedOn fails the test unless err is a refusal for the reason that names the field
func localRefusedOn(t *testing.T, err error, reason, field, what string) {
	t.Helper()
	refusedWith(t, err, reason, what)
	if refusal, _ := fault.Refused(err); refusal.Field != field {
		t.Fatalf("%s refused the field %q, want %s", what, refusal.Field, field)
	}
}

// localPlanSteps returns the detail of each step of the plan the store makes for the query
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

// The chat id of the origin is kept with the text affinity of its column: an int as its digits, a bool as 1 and a float as SQLite spells
// it, while the receipt keeps the value it was given. A chat id the store can't keep, an int past 64 bits, a list or an object, is refused
// only where the row is written, after the epoch, as invalid_params with no row, route or receipt left. A created_at without an offset is
// read on the local clock (upstream test_binding_chat_id_uses_text_affinity, test_binding_refuses_unbindable_chat_ids_atomically,
// test_an_out_of_range_chat_id_raises_the_drivers_overflow_error, test_an_unbindable_chat_id_raises_permanent_store_error_from_the_driver,
// test_naive_binding_timestamp_uses_local_timezone)
func TestReserveKeepsTheChatIDAsTextAndRefusesOneItCannotKeep(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	fraction := 1.2345678901234567
	for n, c := range []struct {
		value any
		want  string
	}{
		{7, "7"}, {true, "1"}, {fraction, fencedText(t, st, `SELECT CAST(? AS TEXT)`, fraction)},
		{int64(math.MinInt64), "-9223372036854775808"}, {int64(math.MaxInt64), "9223372036854775807"},
	} {
		binding := localBinding(fmt.Sprintf("req-chat-%d", n))
		binding.Entry["origin"] = map[string]any{"chat_id": c.value}
		reservedLocal(t, st, epoch, binding)
		if got := fencedText(t, st, `SELECT chat_id FROM sessions WHERE id = ?`, binding.Session); got != c.want {
			t.Errorf("the chat id %v is stored as %q, want %q", c.value, got, c.want)
		}
		stored, err := facet.Receipt(ctx, binding.Session)
		if err != nil {
			t.Fatal(err)
		}
		if origin, _ := stored.Entry["origin"].(map[string]any); !jsonx.Equal(origin["chat_id"], c.value) {
			t.Errorf("the receipt keeps the chat id %v as %v", c.value, origin["chat_id"])
		}
	}

	for n, value := range []any{json.Number("9223372036854775808"), json.Number("-9223372036854775809"), []any{7}, map[string]any{"id": 7}} {
		binding := localBinding(fmt.Sprintf("req-unbindable-%d", n))
		binding.Entry["origin"] = map[string]any{"chat_id": value}
		what := fmt.Sprintf("the chat id %v", value)
		_, err := facet.Reserve(ctx, 0, binding, nil, nil)
		staleEpoch(t, err, what+" under no epoch")
		_, err = facet.Reserve(ctx, epoch, binding, nil, nil)
		localRefusedOn(t, err, fault.ReasonInvalidParams, "entry.origin.chat_id", what)
		if left := readCount(t, st, `SELECT (SELECT COUNT(*) FROM sessions WHERE id = ?1) + (SELECT COUNT(*) FROM gateway_routing WHERE session_key = ?2)
			+ (SELECT COUNT(*) FROM session_receipts WHERE session_id = ?1)`, binding.Session, binding.Route); left != 0 {
			t.Fatalf("%s left %d rows behind", what, left)
		}
	}

	naive := localBinding("req-naive")
	naive.Entry["created_at"] = "2026-09-16T10:00:00"
	reservedLocal(t, st, epoch, naive)
	local, err := authority.ParseISO("2026-09-16T10:00:00")
	if err != nil {
		t.Fatal(err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE id = ? AND started_at = ?`, naive.Session, seconds(local)); n != 1 {
		t.Fatal("a created_at without an offset did not start the row on the local clock")
	}
}

// A reservation without a lineage stores none and reads as its creation id alone, also on the replay, and a lineage stored for the
// receipt, empty or with a session before the creation id, comes back unchanged through the read and the replay, which leaves the stored
// text as it was and inserts no row (upstream test_binding_receipt_and_reservation_replay_keep_stored_lineage,
// test_binding_receipt_without_lineage_defaults_to_its_session)
func TestReserveReplayKeepsTheStoredLineage(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	binding := localBinding("req-lineage")
	reservedLocal(t, st, epoch, binding)
	if n := readCount(t, st, `SELECT COUNT(*) FROM session_receipts WHERE session_id = ? AND lineage_json IS NULL`, binding.Session); n != 1 {
		t.Fatal("a reservation without a lineage stored one")
	}
	if again, err := facet.Reserve(ctx, epoch, binding, nil, nil); err != nil || again.Created ||
		!slices.Equal(again.Binding.Lineage, []string{binding.Session}) {
		t.Fatalf("the replay of a receipt without a lineage = %+v, %v", again, err)
	}
	for stored, want := range map[string][]string{`[]`: {}, `["ancestor","` + binding.Session + `"]`: {"ancestor", binding.Session}} {
		fencedExec(t, st, `UPDATE session_receipts SET lineage_json = ? WHERE session_id = ?`, stored, binding.Session)
		if receipt, err := facet.Receipt(ctx, binding.Session); err != nil || !slices.Equal(receipt.Lineage, want) {
			t.Fatalf("the receipt with the stored lineage %s = %+v, %v", stored, receipt, err)
		}
		if replay, err := facet.Reserve(ctx, epoch, binding, nil, nil); err != nil || replay.Created || !slices.Equal(replay.Binding.Lineage, want) {
			t.Fatalf("the replay over the stored lineage %s = %+v, %v", stored, replay, err)
		}
		if got := fencedText(t, st, `SELECT lineage_json FROM session_receipts WHERE session_id = ?`, binding.Session); got != stored {
			t.Fatalf("the replay rewrote the stored lineage %s as %s", stored, got)
		}
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM sessions`); n != 1 {
		t.Fatalf("the replays left %d rows, want the one reserved", n)
	}
}

// The settings a reservation carries are the model settings of the row it inserts, in their stored canonical form, such as the client a
// create froze under sessions.ClientKey, and a reservation with no settings leaves the row without any. They are in no receipt: a retry
// with other settings replays and leaves the stored settings as they were, and the adoption arm, whose row exists, keeps the settings
// of that row
func TestReserveStartsTheRowWithItsSettings(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	binding := localBinding("req-settings")
	binding.Settings = map[string]any{sessions.ClientKey: map[string]any{"shell": "sh", "names": []any{"PATH"}}, "temperature": 1}
	reservedLocal(t, st, epoch, binding)
	stored, err := authority.StoredObject(binding.Settings)
	if err != nil {
		t.Fatal(err)
	}
	settingsOf := func(session string) string {
		t.Helper()
		return fencedText(t, st, `SELECT model_config FROM sessions WHERE id = ?`, session)
	}
	if got := settingsOf(binding.Session); got != stored {
		t.Fatalf("the settings of the reserved row are %s, want %s", got, stored)
	}
	if got := fencedText(t, st, `SELECT json_extract(model_config, '$.`+sessions.ClientKey+`.shell') FROM sessions WHERE id = ?`,
		binding.Session); got != "sh" {
		t.Fatalf("the client of the reserved row has the shell %q", got)
	}
	retry := localBinding("req-settings")
	retry.Settings = map[string]any{sessions.ClientKey: map[string]any{"shell": "zsh"}}
	if again, err := facet.Reserve(ctx, epoch, retry, nil, nil); err != nil || again.Created {
		t.Fatalf("the retry with other settings = %+v, %v, want the replay", again, err)
	}
	if got := settingsOf(binding.Session); got != stored {
		t.Fatalf("the replay rewrote the settings as %s", got)
	}
	for request, settings := range map[string]map[string]any{"req-nil": nil, "req-none": {}} {
		plain := localBinding(request)
		plain.Settings = settings
		reservedLocal(t, st, epoch, plain)
		if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE id = ? AND model_config IS NULL`, plain.Session); n != 1 {
			t.Fatalf("the reservation %s with no settings stored %s", request, settingsOf(plain.Session))
		}
	}
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at, model_config) VALUES ('old-cli', 'default', 'cli',
		'cli', 1, '{"kept":true}')`)
	adopted := adoptedBinding("old-cli")
	adopted.Settings = map[string]any{"kept": false}
	if receipt := reservedLocal(t, st, epoch, adopted); receipt.Adopted != "old-cli" {
		t.Fatalf("the adopted receipt = %+v", receipt)
	}
	if got := settingsOf("old-cli"); got != `{"kept":true}` {
		t.Fatalf("the adoption arm rewrote the settings of the adopted row as %s", got)
	}
}

// A retry is judged by its create request first, and the frozen client environment and its rules are read only for the same request and
// a client environment the retry sent against a frozen one, the rules before the sent environment and that before the frozen one: a
// stored value that is neither text nor null answers only for a retry that reads it (upstream same_create_retry, retry_matches,
// commit_local_session)
func TestReserveReadsTheFrozenEnvironmentOnlyWhenTheRetryNeedsIt(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	binding := localBinding("req-lazy")
	binding.Policy["client_env_json"] = `{"PATH":"/bin"}`
	binding.Policy["client_env_rules_json"] = `{"behaviour":[],"names":["PATH"],"prefixes":[],"secret":["TOKEN"]}`
	sent := map[string]any{"client_env": map[string]any{"PATH": "/bin"}}
	if made, err := facet.Reserve(ctx, epoch, binding, sent, nil); err != nil || !made.Created {
		t.Fatalf("the reservation with its client environment = %+v, %v", made, err)
	}
	frozen := func(key string, value any) {
		t.Helper()
		fencedExec(t, st, `UPDATE session_receipts SET policy_json = json_set(policy_json, ?, ?) WHERE session_id = ?`, "$."+key, value,
			binding.Session)
	}
	asked := localBinding("req-lazy")
	asked.Policy["request_json"] = `{"model":"model-b"}`
	frozen("client_env_json", 5)
	_, err := facet.Reserve(ctx, epoch, asked, sent, nil)
	refusedWith(t, err, fault.ReasonInvalidParams, "another request over a frozen environment that is no text")
	for what, request := range map[string]map[string]any{
		"no client environment":       {},
		"a client environment no map": {"client_env": []any{"PATH"}},
	} {
		_, err := facet.Reserve(ctx, epoch, binding, request, nil)
		refusedWith(t, err, fault.ReasonInvalidParams, "a retry with "+what+" over a frozen environment that is no text")
	}
	_, err = facet.Reserve(ctx, epoch, binding, sent, nil)
	localRefusedOn(t, err, fault.ReasonStorageUnavailable, "client_env_json", "a retry that reads a frozen environment that is no text")
	frozen("client_env_json", `{"PATH":"/bin"}`)
	frozen("client_env_rules_json", 5)
	_, err = facet.Reserve(ctx, epoch, binding, map[string]any{}, nil)
	refusedWith(t, err, fault.ReasonInvalidParams, "a retry without a client environment over rules that are no text")
	_, err = facet.Reserve(ctx, epoch, binding, sent, nil)
	localRefusedOn(t, err, fault.ReasonStorageUnavailable, "client_env_rules_json", "a retry that reads rules that are no text")
	frozen("client_env_json", nil)
	if again, err := facet.Reserve(ctx, epoch, binding, map[string]any{}, nil); err != nil || again.Created {
		t.Fatalf("a retry without a client environment over none = %+v, %v, want the replay whatever the rules hold", again, err)
	}
}

// An idle end stamps the reason the caller gives, such as the reason a viewer closed with: a reason that does not start the chat over
// leaves the conversation generation where it was and leaves a row that a later turn reopens, while a reason that starts the chat over
// moves the generation once and ends the conversation for good (upstream end_idle_local_session, end_idle_viewer_session,
// end_idle_acp_session, _end_and_bump)
func TestEndIdleStampsTheReasonItIsGiven(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	for _, c := range []struct {
		reason   string
		bumps    int
		reopened bool
	}{{"acp_disconnect", 0, true}, {"cli_close", 0, true}, {sessions.EndIdle, 1, false}} {
		binding := localBinding("req-reason-" + c.reason)
		reservedLocal(t, st, epoch, binding)
		if n, err := facet.EndIdle(ctx, epoch, binding.Session, binding.Session, c.reason); err != nil || n != 1 {
			t.Fatalf("EndIdle for %s = %d, %v", c.reason, n, err)
		}
		if got := fencedText(t, st, `SELECT end_reason FROM sessions WHERE id = ?`, binding.Session); got != c.reason {
			t.Errorf("an idle end for %s stamped %q", c.reason, got)
		}
		if n := readCount(t, st, `SELECT COALESCE(SUM(generation), 0) FROM conversation_generations WHERE session_key = ?`,
			binding.Route); n != c.bumps {
			t.Errorf("an idle end for %s moved the conversation generation to %d, want %d", c.reason, n, c.bumps)
		}
		if _, reopened, err := st.ReopenClosed(ctx, binding.Session, "the next turn", time.Minute); err != nil || reopened != c.reopened {
			t.Errorf("reopening after an idle end for %s = %v, %v, want %v", c.reason, reopened, err, c.reopened)
		}
	}
}

// The probe of an idle end seeks the live rows of the conversation in the session and status index of the ledger and of the worker
// executions, so a session with a long finished history is answered without reading that history (upstream
// test_pending_and_idle_probes_do_not_scan_finished_history, its end_idle probe)
func TestEndIdleProbeReadsOnlyLiveWork(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	steps := localPlanSteps(t, st, idleProbe, "s", "s", "t")
	for _, table := range []string{"admissions", "worker_executions"} {
		if !slices.ContainsFunc(steps, func(step string) bool {
			return strings.Contains(step, "SEARCH "+table+" ") && strings.Contains(step, "(session_id=? AND status=?)")
		}) {
			t.Errorf("the idle probe reads %s, want a seek on the session and the status in %s", strings.Join(steps, "; "), table)
		}
	}
}

// Boot restores a receipt whose target row is open, missing or ended by compression, or whose creation id has a queued, started or
// unknown input or a stored viewer close, and no other: a receipt whose target ended stays for its first use with a settled input or with
// none, a viewer close of another id never counts, and a receipt that moved to another row follows that row (upstream
// test_boot_scan_returns_the_blob_scan_ids_for_every_receipt_shape)
func TestBootIDsRestoresEveryReceiptShapeThatNeedsIt(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	ids := map[string]string{}
	for _, name := range []string{"open", "ended", "compressed", "queued", "started", "unknown", "terminal", "closed", "missing", "routed",
		"routed-ended"} {
		binding := localBinding("req-shape-" + name)
		reservedLocal(t, st, epoch, binding)
		ids[name] = binding.Session
		if name == "open" {
			continue
		}
		reason := "user_exit"
		if name == "compressed" {
			reason = sessions.EndCompression
		}
		fencedExec(t, st, `UPDATE sessions SET ended_at = 5, end_reason = ? WHERE id = ?`, reason, binding.Session)
	}
	for _, status := range []string{"queued", "started", "unknown", "terminal"} {
		outcome := ""
		if status == "terminal" {
			outcome = "completed"
		}
		ledgerInsert(t, st, "shape-"+status, ids[status], "[]", status, outcome, int64(epoch), 1)
	}
	ended := ids["ended"]
	fencedExec(t, st, `INSERT INTO state_meta (key, value) VALUES (?, '{}'), (?, '{}')`, closePrefix+ids["closed"],
		closePrefix+ended[:len(ended)-1])
	for _, row := range []struct{ id, reason string }{{"shape-child-open", ""}, {"shape-child-ended", "user_exit"}} {
		fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at, ended_at, end_reason) VALUES (?, 'default', 'tui', 'tui',
			1, CASE WHEN ? = '' THEN NULL ELSE 5 END, NULLIF(?, ''))`, row.id, row.reason, row.reason)
	}
	for name, target := range map[string]string{"missing": "shape-no-such-row", "routed": "shape-child-open", "routed-ended": "shape-child-ended"} {
		fencedExec(t, st, `UPDATE session_receipts SET target_id = ? WHERE session_id = ?`, target, ids[name])
	}
	got, err := facet.BootIDs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, name := range []string{"open", "compressed", "queued", "started", "unknown", "closed", "missing", "routed"} {
		want = append(want, ids[name])
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("BootIDs = %v, want %v", got, want)
	}
}

// The boot scan reads the creation id and the target of every receipt from idx_receipts_target alone and calls no JSON or LIKE function,
// so it never reads the settings a receipt froze (upstream test_boot_scan_reads_targets_from_the_index_without_parsing_receipts)
func TestBootIDsScanReadsTheTargetIndexOnly(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	steps := localPlanSteps(t, st, bootReceipts, sessions.EndCompression, closePrefix)
	if !slices.ContainsFunc(steps, func(step string) bool { return strings.Contains(step, "COVERING INDEX idx_receipts_target") }) {
		t.Fatalf("the boot scan reads %s, want the receipts from the covering index idx_receipts_target", strings.Join(steps, "; "))
	}
	rows, err := readDB(t, st).QueryContext(t.Context(), "EXPLAIN "+bootReceipts, sessions.EndCompression, closePrefix)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	opcode, function := slices.Index(columns, "opcode"), slices.Index(columns, "p4")
	if opcode < 0 || function < 0 {
		t.Fatalf("the program of the boot scan has the columns %v", columns)
	}
	text := func(v any) string {
		if b, ok := v.([]byte); ok {
			return string(b)
		}
		return fmt.Sprint(v)
	}
	for rows.Next() {
		values := make([]any, len(columns))
		into := make([]any, len(columns))
		for i := range values {
			into[i] = &values[i]
		}
		if err := rows.Scan(into...); err != nil {
			t.Fatal(err)
		}
		op, name := text(values[opcode]), text(values[function])
		if (op == "Function" || op == "PureFunc") && (strings.HasPrefix(name, "json") || strings.HasPrefix(name, "like")) {
			t.Errorf("the boot scan calls %s for every receipt", name)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

// A receipt validates only when its lineage is not empty, has no repeat, runs from its creation id to its target through rows that
// exist, and its tip has no further step; Restorable refuses each the same way and answers a valid receipt with nothing to adopt
// unchanged. A reservation under an id that is not the LocalID of its identity is kept, and its receipt never validates nor restores
// (upstream test_validate_lineage_refuses_receipts_the_rows_do_not_support, test_restorable_judges_the_receipt_as_a_restore_would_commit_it)
func TestValidateLineageRefusesAShapeTheRowsDoNotSupport(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	binding := localBinding("req-shape")
	receipt := reservedLocal(t, st, epoch, binding)
	sid := binding.Session
	if tip, err := facet.ValidateLineage(ctx, receipt); err != nil || tip != sid {
		t.Fatalf("ValidateLineage of a fresh receipt = %q, %v", tip, err)
	}
	if judged, err := facet.Restorable(ctx, receipt); err != nil || !sameReceipt(judged, receipt) {
		t.Fatalf("Restorable of a receipt with nothing to adopt = %+v, %v", judged, err)
	}
	ghost := receipt
	ghost.Entry, ghost.Lineage = bindingEntry("seg-ghost"), []string{sid, "seg-ghost"}
	broken := map[string]authority.Binding{"a lineage through a missing session": ghost}
	for what, lineage := range map[string][]string{"an empty lineage": {}, "a repeated session": {sid, sid}, "a lineage from elsewhere": {"x"}} {
		shaped := receipt
		shaped.Lineage = lineage
		broken[what] = shaped
	}
	underived := localBinding("req-underived")
	underived.Session, underived.Entry = "not-derived", bindingEntry("not-derived")
	broken["a receipt whose creation id is not its LocalID"] = reservedLocal(t, st, epoch, underived)
	for what, shaped := range broken {
		_, err := facet.ValidateLineage(ctx, shaped)
		refusedWith(t, err, fault.ReasonStorageUnavailable, "ValidateLineage of "+what)
		_, err = facet.Restorable(ctx, shaped)
		refusedWith(t, err, fault.ReasonStorageUnavailable, "Restorable of "+what)
	}
}

// A session belongs to a local conversation only when its chat id names the creation id and the receipt's lineage lists it: the creation
// id owns itself, a reset segment is owned by the creation id, and a row that copied the chat id without being a segment owns itself with
// its own row alone. Marks reads the lineage owner only for an id that is marked (upstream
// test_lineage_owner_and_conversation_ids_follow_the_receipt, test_marks_ids_and_lineages, test_target_has_history_counts_messages_and_children)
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
		t.Fatalf("Marks of a fresh receipt = %+v, %v", marks, err)
	}
	if marks, err := facet.Marks(ctx, "other", sid); err != nil || marks != (authority.Marks{}) {
		t.Fatalf("Marks of an unmarked id = %+v, %v", marks, err)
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
		t.Fatalf("HasHistory of a session the store does not have = %v, %v", had, err)
	}
}

// Compression steps that a writer without the receipt published are adopted whole however many there are, and the adopted receipt is
// the one Restorable judged without writing, with nothing more to adopt. Steps that carry another conversation's identity are never
// adoptable, and a routing entry that does not read refuses the adoption and its reads as storage_unavailable while a null one is no
// entry (upstream test_adopt_untracked_compression_appends_the_steps_once, test_restorable_judges_the_receipt_as_a_restore_would_commit_it,
// test_compression_steps_of_another_identity_are_not_adoptable, adoptable_compression, _routed_entry)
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
		t.Fatalf("Restorable wrote the receipt %+v, %v or the route to %s", stored, err, routedTo(binding.Route))
	}
	if err := facet.AdoptCompression(ctx, epoch, sid, receipt); err != nil {
		t.Fatal(err)
	}
	adopted, err := facet.Receipt(ctx, sid)
	if err != nil || !sameReceipt(adopted, judged) || routedTo(binding.Route) != "cmp-2" {
		t.Fatalf("the adopted receipt = %+v, %v, want %+v with its route on cmp-2", adopted, err, judged)
	}
	if tip, err := facet.ValidateLineage(ctx, adopted); err != nil || tip != "cmp-2" {
		t.Fatalf("ValidateLineage of the adopted receipt = %q, %v", tip, err)
	}
	if adoptable, err := facet.CompressionAdoptable(ctx, adopted); err != nil || adoptable {
		t.Fatalf("CompressionAdoptable after the adoption = %v, %v", adoptable, err)
	}

	other := localBinding("req-foreign-steps")
	foreign := reservedLocal(t, st, epoch, other)
	step(other.Session, "cmp-x", other.Route, "someone", 5)
	if adoptable, err := facet.CompressionAdoptable(ctx, foreign); err != nil || adoptable {
		t.Fatalf("CompressionAdoptable over a step of another conversation = %v, %v", adoptable, err)
	}

	unread := localBinding("req-unread-route")
	held := reservedLocal(t, st, epoch, unread)
	step(unread.Session, "cmp-u", unread.Route, unread.Session, 6)
	for _, entry := range []string{`{session_id: "` + unread.Session + `"}`, `[1]`, `{"display_name":"no session"}`} {
		fencedExec(t, st, `UPDATE gateway_routing SET entry_json = ? WHERE session_key = ?`, entry, unread.Route)
		_, err := facet.CompressionAdoptable(ctx, held)
		refusedWith(t, err, fault.ReasonStorageUnavailable, "CompressionAdoptable over the routing entry "+entry)
		_, err = facet.Restorable(ctx, held)
		refusedWith(t, err, fault.ReasonStorageUnavailable, "Restorable over the routing entry "+entry)
		refusedWith(t, facet.AdoptCompression(ctx, epoch, unread.Session, held), fault.ReasonStorageUnavailable,
			"AdoptCompression over the routing entry "+entry)
		if got := fencedText(t, st, `SELECT target_id FROM session_receipts WHERE session_id = ?`, unread.Session); got != unread.Session {
			t.Fatalf("a refused adoption moved the receipt to %s", got)
		}
	}
	fencedExec(t, st, `UPDATE gateway_routing SET entry_json = 'null' WHERE session_key = ?`, unread.Route)
	if adoptable, err := facet.CompressionAdoptable(ctx, held); err != nil || adoptable {
		t.Fatalf("CompressionAdoptable over a null routing entry = %v, %v", adoptable, err)
	}
}

// No file of the store imports the gateway, so the store works out every identity of a local conversation, its id, its receipt and its
// lineage, from the sessions host and its contracts alone (upstream test_runtime_storage_modules_import_without_loading_gateway)
func TestLocalStoreImportsNoGateway(t *testing.T) {
	t.Parallel()
	gateway := "github.com/nickheyer/icebath/v2/internal/gateway"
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
				t.Fatalf("reading an import of %s: %v", name, err)
			}
			if path == gateway || strings.HasPrefix(path, gateway+"/") {
				t.Errorf("%s imports %s", name, path)
			}
		}
	}
	if read == 0 || !slices.Contains(names, "local.go") {
		t.Fatalf("the store files read are %v, which lack local.go", names)
	}
}

// A reset refuses over a registered or running worker of the conversation as over a started input, while a queued follower waits for
// it and stays queued, and the parent's end is stamped on the clock of its start, never before the start or the call (upstream
// test_local_reset_refuses_over_live_compute_worker_but_not_a_queued_follower,
// test_local_reset_stamps_ended_at_on_the_same_float_clock_as_started_at)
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
		refusedWith(t, facet.ResetTarget(ctx, epoch, sid, bindingEntry(child)), fault.ReasonSessionBusy, "a reset over a "+status+" worker")
		if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE id = ? OR (id = ? AND (ended_at IS NOT NULL OR runtime_generation <> 0))`,
			child, sid); n != 0 {
			t.Fatalf("a reset over a %s worker wrote the child or ended the parent", status)
		}
		fencedExec(t, st, `UPDATE worker_executions SET status = 'terminal' WHERE execution_id = ?`, "worker-"+status)
		before := now()
		if err := facet.ResetTarget(ctx, epoch, sid, bindingEntry(child)); err != nil {
			t.Fatalf("the reset once the %s worker ended: %v", status, err)
		}
		if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE id = ? AND ended_at >= started_at AND ended_at >= ? AND runtime_generation = 1`,
			sid, before); n != 1 {
			t.Fatalf("the reset parent of the %s case ended before its start or the call, or kept its generation", status)
		}
		if got := fencedText(t, st, `SELECT status FROM admissions WHERE admission_id = ?`, "follower-"+status); got != "queued" {
			t.Fatalf("the follower of the %s case is %s", status, got)
		}
	}
}
