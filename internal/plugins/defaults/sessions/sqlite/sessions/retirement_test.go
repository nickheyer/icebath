package sessions

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// retiredExpires returns the expires flag of id's marker as text, or "" if none exists.
func retiredExpires(t *testing.T, st *store, id string) string {
	t.Helper()
	if readCount(t, st, `SELECT COUNT(*) FROM retired_sessions WHERE session_id = ?`, id) == 0 {
		return ""
	}
	return fencedText(t, st, `SELECT expires FROM retired_sessions WHERE session_id = ?`, id)
}

// stillThere fails the test unless every session exists in Get with no retirement marker.
func stillThere(t *testing.T, st *store, what string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if _, err := st.Get(t.Context(), id); err != nil {
			t.Fatalf("%s: session %s missing: %v", what, id, err)
		}
		if marker := retiredExpires(t, st, id); marker != "" {
			t.Fatalf("%s: session %s has unexpected retirement marker %q", what, id, marker)
		}
	}
}

// goneForGood fails the test unless no session exists in Get and each has a permanent user-delete marker.
func goneForGood(t *testing.T, st *store, what string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if _, err := st.Get(t.Context(), id); !errors.Is(err, sessions.ErrNotFound) {
			t.Fatalf("%s: session %s still readable: %v", what, id, err)
		}
		if marker := retiredExpires(t, st, id); marker != "0" {
			t.Fatalf("%s: marker for %s = %q, want 0 (permanent)", what, id, marker)
		}
		retiredAs(t, st, id, true)
	}
}

// retiringIn runs fn inside a store write transaction and fails the test on error.
func retiringIn(t *testing.T, st *store, fn func(tx *sql.Tx) error) {
	t.Helper()
	if err := st.write(t.Context(), fn); err != nil {
		t.Fatal(err)
	}
}

// retiredSession inserts a session row with surface set to source.
func retiredSession(t *testing.T, st *store, id, source string) {
	t.Helper()
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES (?, 'default', ?, ?, 1)`, id, source, source)
}

// Delete rejects sessions or reachable subagents with live work
// (unknown_execution for unknown outcomes, session_busy otherwise) and succeeds
// once settled, archiving admissions and workers.
func TestDeleteRefusesLiveWork(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	for _, c := range []struct {
		name, admission, worker, reason string
	}{
		{"queued input", "queued", "", fault.ReasonSessionBusy},
		{"started input", "started", "", fault.ReasonSessionBusy},
		{"unknown input", "unknown", "", fault.ReasonUnknownExecution},
		{"registered execution", "", "registered", fault.ReasonSessionBusy},
		{"running execution", "", "running", fault.ReasonSessionBusy},
		{"unknown execution", "", "unknown", fault.ReasonUnknownExecution},
		{"queued input with unknown execution", "queued", "unknown", fault.ReasonUnknownExecution},
	} {
		root := authoritySession(t, st)
		sub := besideSession(t, st, "default", root)
		if c.admission != "" {
			var epoch, generation any
			if c.admission != "queued" {
				epoch, generation = int64(1), int64(1)
			}
			ledgerInsert(t, st, "input-"+sub, sub, "[]", c.admission, "", epoch, generation)
		}
		if c.worker != "" {
			endsWorker(t, st, "worker-"+sub, sub, c.worker)
		}
		removed, err := st.Delete(ctx, root)
		refusedWith(t, err, c.reason, c.name)
		if len(removed) != 0 {
			t.Fatalf("%s: rejected delete removed %v", c.name, removed)
		}
		stillThere(t, st, c.name, root, sub)
		fencedExec(t, st, `UPDATE admissions SET status = 'terminal', outcome = 'cancelled', settled_at = 1 WHERE session_id = ?`, sub)
		fencedExec(t, st, `UPDATE worker_executions SET status = 'terminal' WHERE session_id = ?`, sub)
		if removed, err := st.Delete(ctx, root); err != nil || !slices.Equal(removed, []string{root, sub}) {
			t.Fatalf("%s: post-settle delete removed %v: %v", c.name, removed, err)
		}
		goneForGood(t, st, c.name, root, sub)
		admitted, worked := 0, 0
		if c.admission != "" {
			admitted = 1
		}
		if c.worker != "" {
			worked = 1
		}
		if n := readCount(t, st, `SELECT COUNT(*) FROM retired_admissions WHERE session_id = ?`, sub); n != admitted {
			t.Fatalf("%s: retired_admissions count = %d, want %d", c.name, n, admitted)
		}
		if n := readCount(t, st, `SELECT COUNT(*) FROM retired_workers WHERE session_id = ?`, sub); n != worked {
			t.Fatalf("%s: retired_workers count = %d, want %d", c.name, n, worked)
		}
		if n := readCount(t, st, `SELECT (SELECT COUNT(*) FROM admissions WHERE session_id = ?1) + (SELECT COUNT(*) FROM worker_executions
			WHERE session_id = ?1)`, sub); n != 0 {
			t.Fatalf("%s: %d live ledger rows remained after delete", c.name, n)
		}
	}
}

// Delete preserves retry metadata (compacted admissions, worker receipt digests
// with finish-only results, redacted mutation receipts) while stripping user text.
func TestDeleteKeepsTombstonesForExactRetries(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	id := settledInput(t, st, l, epoch, session, "r1", now())
	endsWorker(t, st, "exec-1", session, "terminal")
	endsWorker(t, st, "exec-2", session, "terminal")
	closing, err := workers.Digest(session, workers.OpFinish, "{}")
	if err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `INSERT INTO worker_receipts (execution_id, sequence, payload_digest, result_json) VALUES ('exec-1', 1, 'read-digest', ?),
		('exec-1', 2, ?, '{"status":"terminal"}'), ('exec-2', 1, 'history-digest', ?)`, `{"messages":[{"role":"user","content":"a private line"}]}`,
		closing, `{"messages":[{"role":"user","content":"a failed turn line"}]}`)
	other := authoritySession(t, st)
	for fingerprint, receipt := range map[string]string{
		"own":     `{"digest":"d1","result":{"session_id":"` + session + `","title":"a private title","revision":2}}`,
		"naming":  `{"digest":"d2","result":{"session_id":"` + other + `","target_session_id":"` + session + `","summary":"redacted summary"}}`,
		"another": `{"digest":"d3","result":{"session_id":"` + other + `","title":"kept"}}`,
		"message": `{"digest":"d4","result":{"session_id":"` + other + `","target_message":{"session_id":"` + session +
			`","text":"a rewound line"},"rewound_count":2}}`,
		"previous": `{"digest":"d5","result":{"session_id":"` + other + `","previous_target_session_id":"` + session +
			`","title":"an old title"}}`,
		"result": `{"digest":"d6","result":{"session_id":"` + session + `","summary":"a summary"}}`,
		"loose":  `{"digest":"d7","result":{"session_id":"` + other + `","summary":"a loose summary","ratio":NaN}}`,
	} {
		owner := other
		if fingerprint == "own" || fingerprint == "loose" {
			owner = session
		}
		fencedExec(t, st, `INSERT INTO mutation_receipts (fingerprint, session_id, receipt_json, created_at) VALUES (?, ?, ?, ?)`, fingerprint,
			owner, receipt, now())
	}
	for _, key := range []string{closePrefix + session, deferredPrefix + session, adoptedPrefix + session} {
		fencedExec(t, st, `INSERT INTO state_meta (key, value) VALUES (?, '{}')`, key)
	}
	if removed, err := st.Delete(ctx, session); err != nil || !slices.Equal(removed, []string{session}) {
		t.Fatalf("Delete() = %v, %v", removed, err)
	}
	goneForGood(t, st, "delete", session)
	expiringAre(t, st, []string{session})
	kept, err := l.Get(ctx, id)
	if err != nil || kept == nil || kept.Retired.IsZero() || kept.Status != authority.AdmissionTerminal || len(kept.Payload.Keys()) != 0 {
		t.Fatalf("retired input Get() = %+v, %v", kept, err)
	}
	found, err := l.SettledResult(ctx, id, nil)
	if err != nil || found == nil {
		t.Fatalf("SettledResult() = %+v, %v", found, err)
	}
	inner, _ := found.Result.Value("result").(*jsonx.Object)
	messages, listed := inner.Value("messages").([]any)
	usage, _ := jsonx.DecodeLoose([]byte(`{"input_tokens":7,"output_tokens":3}`))
	if inner.Value("final_response") != "reply to r1" || inner.Value("completed") != true || !listed || len(messages) != 0 ||
		!jsonx.Equal(found.Result.Value("usage"), usage) {
		t.Fatalf("compacted result = %s, want reply, flags, and usage without transcript", jsonx.Text(found.Result))
	}
	for _, key := range []string{"last_reasoning", "tools", "_turn_user_row"} {
		if _, held := inner.Get(key); held {
			t.Fatalf("compacted result retained %s: %s", key, jsonx.Text(found.Result))
		}
	}
	again, created, err := l.Admit(ctx, admInput(epoch, session, "r1", "ask r1"))
	if err != nil || created || again.ID != id || again.Retired.IsZero() {
		t.Fatalf("exact retry = %+v, %v, %v", again, created, err)
	}
	_, _, err = l.Admit(ctx, admInput(epoch, session, "r2", "ask r2"))
	refusedWith(t, err, fault.ReasonNotFound, "new request ID")
	_, _, err = l.Admit(ctx, admInput(epoch, session, "r1", "another text"))
	refusedWith(t, err, fault.ReasonAdmissionConflict, "conflicting payload")
	var receipts []keptReceipt
	if err := json.Unmarshal([]byte(fencedText(t, st, `SELECT receipts_json FROM retired_workers WHERE execution_id = 'exec-1'`)), &receipts); err != nil {
		t.Fatal(err)
	}
	if len(receipts) != 2 || receipts[0].Sequence != 1 || receipts[0].Digest != "read-digest" || receipts[0].Result != nil ||
		receipts[1].Digest != closing || receipts[1].Result == nil || *receipts[1].Result != `{"status":"terminal"}` {
		t.Fatalf("retired worker receipts = %+v", receipts)
	}
	if got := fencedText(t, st, `SELECT session_id || ' ' || kind || ' ' || last_sequence FROM retired_workers WHERE execution_id = 'exec-1'`); got !=
		session+" compute 0" {
		t.Fatalf("retired worker row = %s", got)
	}
	receipts = nil
	if err := json.Unmarshal([]byte(fencedText(t, st, `SELECT receipts_json FROM retired_workers WHERE execution_id = 'exec-2'`)), &receipts); err != nil {
		t.Fatal(err)
	}
	if len(receipts) != 1 || receipts[0].Sequence != 1 || receipts[0].Digest != "history-digest" || receipts[0].Result != nil {
		t.Fatalf("retired worker receipts without finish = %+v", receipts)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM worker_receipts WHERE execution_id IN ('exec-1', 'exec-2')`); n != 0 {
		t.Fatalf("%d worker receipts remained after delete", n)
	}
	for fingerprint, want := range map[string]string{
		"own":     `{"digest":"d1","result":{"revision":2,"session_id":"` + session + `","title":null}}`,
		"naming":  `{"digest":"d2","result":{"session_id":"` + other + `","summary":null,"target_session_id":"` + session + `"}}`,
		"another": `{"digest":"d3","result":{"session_id":"` + other + `","title":"kept"}}`,
		"message": `{"digest":"d4","result":{"rewound_count":2,"session_id":"` + other + `","target_message":null}}`,
		"previous": `{"digest":"d5","result":{"previous_target_session_id":"` + session + `","session_id":"` + other +
			`","title":null}}`,
		"result": `{"digest":"d6","result":{"session_id":"` + session + `","summary":null}}`,
	} {
		stored, err := jsonx.DecodeLoose([]byte(fencedText(t, st, `SELECT receipt_json FROM mutation_receipts WHERE fingerprint = ?`, fingerprint)))
		wanted, _ := jsonx.DecodeLoose([]byte(want))
		if err != nil || !jsonx.Equal(stored, wanted) {
			t.Fatalf("mutation receipt %s = %s, want %s", fingerprint, jsonx.Text(stored), want)
		}
	}
	if got, want := fencedText(t, st, `SELECT receipt_json FROM mutation_receipts WHERE fingerprint = 'loose'`),
		`{"digest":"d7","result":{"ratio":NaN,"session_id":"`+other+`","summary":null}}`; got != want {
		t.Fatalf("non-canonical mutation receipt = %s, want %s", got, want)
	}
	retained := fencedText(t, st, `SELECT COALESCE((SELECT group_concat(COALESCE(result_json, ''), ' ') FROM retired_admissions), '') || ' ' ||
		COALESCE((SELECT group_concat(receipts_json, ' ') FROM retired_workers), '') || ' ' ||
		COALESCE((SELECT group_concat(receipt_json, ' ') FROM mutation_receipts), '')`)
	for _, secret := range []string{"ask r1", "weighing", "a private line", "a failed turn line", "a private title", "redacted summary",
		"a rewound line", "an old title", "a summary", "a loose summary"} {
		if strings.Contains(retained, secret) {
			t.Fatalf("retained tombstones/receipts leaked %q: %s", secret, retained)
		}
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key IN (?, ?, ?)`, closePrefix+session, deferredPrefix+session,
		adoptedPrefix+session); n != 0 {
		t.Fatalf("%d state_meta rows remained after delete", n)
	}
	var retired *fault.Retired
	if _, err := st.CreateExclusive(ctx, &sessionsv1.Session{Id: session, Profile: "default", Source: "cli"}, ""); !errors.As(err, &retired) {
		t.Fatalf("create deleted ID = %v", err)
	}
}

// Deleting a session drops all routes targeting it across scopes and blocks re-saving routes to that ID.
func TestDeleteDropsRoutesNamingTheDeletedIDs(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	root := authoritySession(t, st)
	sub := besideSession(t, st, "default", root)
	other := authoritySession(t, st)
	entry := func(id string) string { return `{"session_id":"` + id + `"}` }
	for _, route := range []struct{ scope, key, session string }{
		{"one", "chat-root", root}, {"two", "chat-root", root}, {"two", "chat-sub", sub}, {"one", "chat-other", other},
	} {
		if err := st.SetRoute(ctx, route.scope, route.key, entry(route.session)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.Delete(ctx, root); err != nil {
		t.Fatal(err)
	}
	one, err := st.Routes(ctx, "one")
	if err != nil || len(one) != 1 || one["chat-other"] != entry(other) {
		t.Fatalf("scope one routes = %v, %v", one, err)
	}
	two, err := st.Routes(ctx, "two")
	if err != nil || len(two) != 0 {
		t.Fatalf("scope two routes = %v, %v", two, err)
	}
	if err := st.SetRoute(ctx, "one", "chat-new", entry(root)); err != nil {
		t.Fatal(err)
	}
	if one, err := st.Routes(ctx, "one"); err != nil || len(one) != 1 {
		t.Fatalf("saving route to deleted ID left %v, %v", one, err)
	}
}

// pruneTombstones removes expired retired admissions, workers, expiration markers, epochs, and
// orphaned mutation receipts past the retry horizon while preserving user-delete
// markers and live records.
func TestPruneTombstonesReapsWhatAgedPastTheHorizon(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	old, fresh := beyondHorizon(), now()
	live := authoritySession(t, st)
	for id, at := range map[string]float64{"old": old, "fresh": fresh} {
		fencedExec(t, st, `INSERT INTO retired_admissions (admission_id, seq, request_id, principal_id, session_id, payload_digest, intent, outcome,
			retired_at) VALUES (?, 1, ?, 'local:p', 'gone', 'd', 'queue', 'completed', ?)`, id, id, at)
		fencedExec(t, st, `INSERT INTO retired_workers (execution_id, session_id, kind, owner_epoch, generation, last_sequence, receipts_json,
			retired_at) VALUES (?, 'gone', 'compute', 1, 1, 0, '[]', ?)`, id, at)
		fencedExec(t, st, `INSERT INTO runtime_epochs (holder, instance, began_at, retired_at) VALUES (?, 'test', 1, ?)`, "ended-"+id, at)
	}
	fencedExec(t, st, `INSERT INTO runtime_epochs (holder, instance, began_at) VALUES ('running', 'test', 1)`)
	retiredMarker(t, st, "swept-old", old, true)
	retiredMarker(t, st, "swept-fresh", fresh, true)
	retiredMarker(t, st, "deleted-old", old, false)
	retiredMarker(t, st, "deleted-fresh", fresh, false)
	for fingerprint, row := range map[string][2]any{
		"gone-old":          {"deleted-old", old},
		"gone-recently":     {"deleted-fresh", old},
		"gone-young":        {"swept-gone", fresh},
		"live-old":          {live, old},
		"never-retired-old": {"unknown", old},
	} {
		fencedExec(t, st, `INSERT INTO mutation_receipts (fingerprint, session_id, receipt_json, created_at) VALUES (?, ?, '{}', ?)`, fingerprint,
			row[0], row[1])
	}
	retiringIn(t, st, func(tx *sql.Tx) error { return pruneTombstones(t.Context(), tx) })
	for query, want := range map[string]int{
		`SELECT COUNT(*) FROM retired_admissions WHERE admission_id = 'fresh'`:                                      1,
		`SELECT COUNT(*) FROM retired_admissions`:                                                                   1,
		`SELECT COUNT(*) FROM retired_workers WHERE execution_id = 'fresh'`:                                         1,
		`SELECT COUNT(*) FROM retired_workers`:                                                                      1,
		`SELECT COUNT(*) FROM runtime_epochs WHERE holder IN ('ended-fresh', 'running')`:                            2,
		`SELECT COUNT(*) FROM runtime_epochs WHERE holder = 'ended-old'`:                                            0,
		`SELECT COUNT(*) FROM retired_sessions WHERE session_id IN ('swept-fresh', 'deleted-old', 'deleted-fresh')`: 3,
		`SELECT COUNT(*) FROM retired_sessions WHERE session_id = 'swept-old'`:                                      0,
		`SELECT COUNT(*) FROM mutation_receipts WHERE fingerprint IN ('gone-recently', 'gone-young', 'live-old')`:   3,
		`SELECT COUNT(*) FROM mutation_receipts WHERE fingerprint IN ('gone-old', 'never-retired-old')`:             0,
	} {
		if n := readCount(t, st, query); n != want {
			t.Errorf("%s counts %d, want %d", query, n, want)
		}
	}
	retiredAs(t, st, "deleted-old", true)
	retiredAs(t, st, "swept-old", false)
	db := ledgerDB(t)
	for query, index := range map[string]string{
		tombstoneReaps[0]: "idx_retired_admissions_at",
		tombstoneReaps[1]: "idx_retired_workers_at",
		tombstoneReaps[2]: "idx_retired_sessions_expiring",
	} {
		ledgerPlan(t, db, index, query, 0.0)
	}
}

// DiscardUnadmitted removes and permanently retires sessions with settled admissions, ended workers, or local receipts.
func TestDiscardUnadmittedRetiresASessionInUse(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	epoch := begunEpoch(t, st, "discard")
	walkSession(t, st, "real", "", "", "")
	walkSession(t, st, "real-sub", "real", sessions.RelationSubagent, "")
	ledgerInsert(t, st, "real-turn", "real", "[]", "terminal", "completed", int64(epoch), 1)
	walkSession(t, st, "worked", "", "", "")
	endsWorker(t, st, "worked-exec", "worked", "terminal")
	local := authority.LocalID("default", "uid:7", "req")
	endsSession(t, st, local, "", "")
	endsReceipt(t, st, local, local, "")
	for id, want := range map[string][]string{"real": {"real", "real-sub"}, "worked": {"worked"}, local: {local}} {
		removed, err := st.DiscardUnadmitted(ctx, id)
		if err != nil || !slices.Equal(removed, want) {
			t.Fatalf("DiscardUnadmitted(%s) = %v, %v, want %v", id, removed, err, want)
		}
		goneForGood(t, st, "discard "+id, want...)
		var retired *fault.Retired
		_, err = st.CreateExclusive(ctx, &sessionsv1.Session{Id: id, Profile: "default", Source: "cli"}, "")
		if !errors.As(err, &retired) {
			t.Fatalf("create discarded ID %s = %v", id, err)
		}
		refusedWith(t, err, fault.ReasonSessionDeleted, "create "+id)
	}
	for query, want := range map[string]int{
		`SELECT COUNT(*) FROM retired_admissions WHERE admission_id = 'real-turn' AND session_id = 'real'`: 1,
		`SELECT COUNT(*) FROM retired_workers WHERE execution_id = 'worked-exec'`:                          1,
		`SELECT COUNT(*) FROM session_receipts`:                                                            0,
	} {
		if n := readCount(t, st, query); n != want {
			t.Fatalf("%s counts %d, want %d", query, n, want)
		}
	}
}

// Sweep markers never shorten permanent delete markers, while user deletes promote sweep markers to permanent.
func TestRetireNeverShortensAMarker(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	old := beyondHorizon()
	retiredMarker(t, st, "kept", old, false)
	retiredMarker(t, st, "again", old, true)
	retiredMarker(t, st, "promoted", now(), true)
	retiringIn(t, st, func(tx *sql.Tx) error {
		if err := retire(t.Context(), tx, []string{"kept", "again", "new"}, map[string]bool{"kept": true, "again": true, "new": true}, ""); err != nil {
			return err
		}
		return retire(t.Context(), tx, []string{"promoted"}, nil, "")
	})
	for query, want := range map[string]int{
		`SELECT COUNT(*) FROM retired_sessions WHERE session_id = 'kept' AND expires = 0 AND retired_at < ?`:      1,
		`SELECT COUNT(*) FROM retired_sessions WHERE session_id = 'again' AND expires = 1 AND retired_at >= ?`:    1,
		`SELECT COUNT(*) FROM retired_sessions WHERE session_id = 'new' AND expires = 1 AND retired_at >= ?`:      1,
		`SELECT COUNT(*) FROM retired_sessions WHERE session_id = 'promoted' AND expires = 0 AND retired_at >= ?`: 1,
	} {
		if n := readCount(t, st, query, now()-3600); n != want {
			t.Fatalf("%s counts %d, want %d", query, n, want)
		}
	}
	retiredAs(t, st, "kept", true)
	retiredAs(t, st, "again", true)
	expiringAre(t, st, []string{"kept", "again", "new", "promoted"}, "again", "new")
}

// retirePrunable skips sessions with live work or incomplete local conversations
// and gives derived IDs permanent retirement markers.
func TestRetirePrunableSkipsLiveWorkAndKeepsConversationsWhole(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	for id, source := range map[string]string{"idle": "tui", "busy": "tui", "bot": "tui", "room_1": authority.RoomSource,
		"api-0123456789abcdef": authority.APISource, "user-42": authority.APISource, "dropped": "tui", "pair-a": "tui", "pair-b": "tui"} {
		retiredSession(t, st, id, source)
	}
	ledgerInsert(t, st, "busy-input", "busy", "[]", "queued", "", nil, nil)
	split := authority.LocalID("default", "uid:7", "req")
	retiredSession(t, st, split, "tui")
	retiredSession(t, st, "split-tip", "tui")
	endsReceipt(t, st, split, "split-tip", `["`+split+`","split-tip"]`)
	fencedExec(t, st, `INSERT INTO session_receipts (session_id, profile, principal_id, request_id, route, target_id, entry_json, policy_json,
		created_at) VALUES ('bot', 'default', 'local:p', 'bot-chat:owned', 'route:bot', 'bot', '{}', '{}', 1)`)
	fencedExec(t, st, `INSERT INTO session_receipts (session_id, profile, principal_id, request_id, route, target_id, entry_json, policy_json,
		lineage_json, created_at) VALUES ('pair-a', 'default', 'local:p', 'pair', 'route:pair', 'pair-b', '{}', '{}', '["pair-a","pair-b"]', 1)`)
	asked := []string{"idle", "busy", split, "bot", "room_1", "api-0123456789abcdef", "user-42", "dropped", "pair-a", "pair-b", "idle"}
	var keeps [][]string
	keep := func(ids []string) ([]string, error) {
		keeps = append(keeps, slices.Clone(ids))
		return slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == "dropped" || id == "pair-b" }), nil
	}
	var fenced []string
	retiringIn(t, st, func(tx *sql.Tx) error {
		var err error
		fenced, err = retirePrunable(ctx, tx, asked, "", keep)
		return err
	})
	if want := []string{"idle", "bot", "room_1", "api-0123456789abcdef", "user-42"}; !slices.Equal(fenced, want) {
		t.Fatalf("retirePrunable = %v, want %v", fenced, want)
	}
	if len(keeps) != 2 || !slices.Equal(keeps[1], []string{"idle", "bot", "room_1", "api-0123456789abcdef", "user-42"}) {
		t.Fatalf("keep calls = %v, want second stabilized pass", keeps)
	}
	for id, want := range map[string]string{"idle": "1", "user-42": "1", "bot": "0", "room_1": "0", "api-0123456789abcdef": "0", "busy": "",
		split: "", "split-tip": "", "dropped": "", "pair-a": "", "pair-b": ""} {
		if got := retiredExpires(t, st, id); got != want {
			t.Errorf("marker for %s = %q, want %q", id, got, want)
		}
	}
	retiringIn(t, st, func(tx *sql.Tx) error {
		var err error
		fenced, err = retirePrunable(ctx, tx, []string{"split-tip", split}, "", nil)
		return err
	})
	if !slices.Equal(fenced, []string{"split-tip", split}) {
		t.Fatalf("complete conversation sweep = %v", fenced)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM session_receipts WHERE session_id = ?`, split); n != 0 {
		t.Fatalf("receipt for swept conversation remained")
	}
	// Past the horizon, non-derived sweep markers expire while derived-ID markers remain permanent.
	fencedExec(t, st, `UPDATE retired_sessions SET retired_at = ?`, beyondHorizon())
	retiringIn(t, st, func(tx *sql.Tx) error { return pruneTombstones(ctx, tx) })
	for id, want := range map[string]bool{"idle": false, "user-42": false, split: false, "split-tip": false, "bot": true, "room_1": true,
		"api-0123456789abcdef": true} {
		retiredAs(t, st, id, want)
	}
}

// DeleteIfEmpty removes only unused standalone sessions with expiring markers and rejects empty sessions with queued inputs as busy.
func TestDeleteIfEmptyRemovesOnlyAnUnusedSession(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	empty := authoritySession(t, st)
	if removed, err := st.DeleteIfEmpty(ctx, empty); err != nil || !slices.Equal(removed, []string{empty}) {
		t.Fatalf("DeleteIfEmpty(empty) = %v, %v", removed, err)
	}
	if _, err := st.Get(ctx, empty); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("empty session still readable: %v", err)
	}
	expiringAre(t, st, []string{empty}, empty)
	titled, messaged, parent, leased := authoritySession(t, st), authoritySession(t, st), authoritySession(t, st), authoritySession(t, st)
	fencedExec(t, st, `UPDATE sessions SET title = 'kept' WHERE id = ?`, titled)
	fencedExec(t, st, `INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES (?, 'user', 'hi', 1, 'uid-1')`, messaged)
	besideSession(t, st, "default", parent)
	conversation := fencedText(t, st, `SELECT COALESCE(NULLIF(conversation_id, ''), id) FROM sessions WHERE id = ?`, leased)
	fencedExec(t, st, `INSERT INTO session_turn_leases (conversation_id, holder, acquired_at, expires_at) VALUES (?, 'live', 1, ?)`, conversation,
		now()+3600)
	segment := authority.LocalID("default", "uid:7", "req")
	retiredSession(t, st, segment, "tui")
	retiredSession(t, st, "segment-tip", "tui")
	endsReceipt(t, st, segment, "segment-tip", `["`+segment+`","segment-tip"]`)
	for _, id := range []string{titled, messaged, parent, leased, "segment-tip", "missing"} {
		if removed, err := st.DeleteIfEmpty(ctx, id); err != nil || len(removed) != 0 {
			t.Fatalf("DeleteIfEmpty(%s) = %v, %v, want nothing deleted", id, removed, err)
		}
	}
	stillThere(t, st, "sessions in use", titled, messaged, parent, leased, "segment-tip")
	waiting := authoritySession(t, st)
	ledgerInsert(t, st, "waiting-input", waiting, "[]", "queued", "", nil, nil)
	_, err := st.DeleteIfEmpty(ctx, waiting)
	refusedWith(t, err, fault.ReasonSessionBusy, "empty session with queued input")
	stillThere(t, st, "session with queued input", waiting)
}

// DeleteChecked verifies expected targets, transcript marks, and active turn leases or compression locks before deleting.
func TestDeleteCheckedDeletesOnlyWhatTheCallerSaw(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	root := authoritySession(t, st)
	sub := besideSession(t, st, "default", root)
	other := authoritySession(t, st)
	seen := func(ids ...string) map[string]sessions.Seen {
		marks := map[string]sessions.Seen{}
		for _, id := range ids {
			count, last, revision, err := st.TranscriptMark(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			marks[id] = sessions.Seen{Count: count, Last: last, Revision: revision}
		}
		return marks
	}
	if removed, err := st.DeleteChecked(ctx, root, sessions.DeleteCheck{Targets: []string{root}}); err != nil || len(removed) != 0 {
		t.Fatalf("check missing subagent removed %v, %v", removed, err)
	}
	before := seen(root, other)
	fencedExec(t, st, `INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES (?, 'user', 'late', 1, 'late-1')`, root)
	if removed, err := st.DeleteChecked(ctx, root, sessions.DeleteCheck{Targets: []string{sub, root}, Seen: before}); err != nil || len(removed) != 0 {
		t.Fatalf("stale transcript mark removed %v, %v", removed, err)
	}
	stillThere(t, st, "refused checks", root, sub, other)
	conversation := fencedText(t, st, `SELECT COALESCE(NULLIF(conversation_id, ''), id) FROM sessions WHERE id = ?`, sub)
	fencedExec(t, st, `INSERT INTO session_turn_leases (conversation_id, holder, acquired_at, expires_at) VALUES (?, 'live', 1, ?)`, conversation,
		now()+3600)
	var guarded *fault.Conflict
	_, err := st.DeleteChecked(ctx, root, sessions.DeleteCheck{Guarded: true})
	if !errors.Is(err, fault.ErrWriteGuarded) || !errors.As(err, &guarded) || guarded.ID != root {
		t.Fatalf("guarded delete over leased subagent = %v", err)
	}
	if _, err := st.DeleteChecked(ctx, root, sessions.DeleteCheck{}); !errors.Is(err, fault.ErrTurnLeaseLost) {
		t.Fatalf("unguarded delete over leased subagent = %v", err)
	}
	stillThere(t, st, "leased delete", root, sub)
	fencedExec(t, st, `DELETE FROM session_turn_leases WHERE conversation_id = ?`, conversation)
	removed, err := st.DeleteChecked(ctx, root, sessions.DeleteCheck{Targets: []string{sub, root, sub}, Seen: seen(root, other), Guarded: true})
	if err != nil || !slices.Equal(removed, []string{root, sub}) {
		t.Fatalf("matching check removed %v, %v", removed, err)
	}
	goneForGood(t, st, "matching check", root, sub)
	stillThere(t, st, "covered session", other)
	if removed, err := st.DeleteChecked(ctx, root, sessions.DeleteCheck{Targets: []string{root}}); err != nil || len(removed) != 0 {
		t.Fatalf("missing session with expected targets = %v, %v", removed, err)
	}
	if _, err := st.DeleteChecked(ctx, root, sessions.DeleteCheck{}); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("missing session without targets = %v", err)
	}
}

// Colliding with an unexpired retired admission or worker tombstone rolls back the delete as a permanent error until the tombstone expires.
func TestTombstoneCollisionRollsTheDeleteBack(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	first := authoritySession(t, st)
	endsWorker(t, st, "worker", first, "terminal")
	if _, err := st.Delete(ctx, first); err != nil {
		t.Fatal(err)
	}
	second := authoritySession(t, st)
	endsWorker(t, st, "worker", second, "terminal")
	fencedExec(t, st, `INSERT INTO worker_receipts (execution_id, sequence, payload_digest, result_json) VALUES ('worker', 1, 'd', '{}')`)
	for range 2 {
		if _, err := st.Delete(ctx, second); !errors.Is(err, fault.ErrPermanent) {
			t.Fatalf("delete over existing worker tombstone = %v", err)
		}
		stillThere(t, st, "refused delete", second)
		if n := readCount(t, st, `SELECT COUNT(*) FROM worker_receipts WHERE execution_id = 'worker'`); n != 1 {
			t.Fatalf("refused delete left %d receipts", n)
		}
	}
	fencedExec(t, st, `UPDATE retired_workers SET retired_at = ? WHERE execution_id = 'worker'`, beyondHorizon())
	if _, err := st.Delete(ctx, second); err != nil {
		t.Fatalf("delete after tombstone expiry: %v", err)
	}
	if got := fencedText(t, st, `SELECT session_id FROM retired_workers WHERE execution_id = 'worker'`); got != second {
		t.Fatalf("retired worker session_id = %s, want %s", got, second)
	}
	again := authoritySession(t, st)
	ledgerInsert(t, st, "input", again, "[]", "terminal", "completed", int64(1), int64(1))
	if _, err := st.Delete(ctx, again); err != nil {
		t.Fatal(err)
	}
	retiredSession(t, st, again, "app")
	ledgerInsert(t, st, "input", again, "[]", "terminal", "completed", int64(1), int64(1))
	if _, err := st.Delete(ctx, again); !errors.Is(err, fault.ErrPermanent) {
		t.Fatalf("delete over existing admission tombstone = %v", err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM admissions WHERE admission_id = 'input'`); n != 1 {
		t.Fatalf("refused delete left %d live inputs", n)
	}
}

// deleteInTransaction enforces pin checks when requested, advances conversation generations, and detaches surviving branches.
func TestDeleteInTransactionKeepsPinsAndAdvancesWhatItLeaves(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	endsSession(t, st, "root", "chat-1", "")
	walkSession(t, st, "root-sub", "root", sessions.RelationSubagent, "")
	walkSession(t, st, "root-branch", "root", sessions.RelationBranch, "")
	fencedExec(t, st, `UPDATE sessions SET pinned = 1 WHERE id = 'root-sub'`)
	revision := readCount(t, st, `SELECT runtime_revision FROM sessions WHERE id = 'root-branch'`)
	err := st.write(ctx, func(tx *sql.Tx) error {
		_, err := st.deleteInTransaction(ctx, tx, "root", "", true, nil)
		return err
	})
	refusedWith(t, err, fault.ReasonSessionPinned, "delete with keepPinned")
	stillThere(t, st, "pinned delete", "root", "root-sub", "root-branch")
	var removed []string
	retiringIn(t, st, func(tx *sql.Tx) error {
		var err error
		removed, err = st.deleteInTransaction(ctx, tx, "root", "", false, nil)
		return err
	})
	if !slices.Equal(removed, []string{"root", "root-sub"}) {
		t.Fatalf("deleteInTransaction removed %v", removed)
	}
	goneForGood(t, st, "delete", "root", "root-sub")
	if n := readCount(t, st, `SELECT generation FROM conversation_generations WHERE source = 'tui' AND session_key = 'chat-1'`); n != 1 {
		t.Fatalf("conversation generation = %d, want 1", n)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE id = 'root-branch' AND parent_session_id IS NULL AND runtime_revision = ?`,
		revision+1); n != 1 {
		t.Fatalf("branch did not detach or bump revision")
	}
}

// Clear rejects profiles with live work and retires all sessions in the target profile once settled.
func TestClearRefusesLiveWorkAndRetiresTheProfile(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	work := besideSession(t, st, "work", "")
	stays := authoritySession(t, st)
	ledgerInsert(t, st, "work-input", work, "[]", "queued", "", nil, nil)
	refusedWith(t, st.Clear(ctx, "work"), fault.ReasonSessionBusy, "Clear with queued input")
	stillThere(t, st, "refused Clear", work)
	fencedExec(t, st, `UPDATE admissions SET status = 'terminal', outcome = 'cancelled', settled_at = 1 WHERE admission_id = 'work-input'`)
	if err := st.Clear(ctx, "work"); err != nil {
		t.Fatal(err)
	}
	goneForGood(t, st, "Clear", work)
	stillThere(t, st, "other profile", stays)
	if n := readCount(t, st, `SELECT COUNT(*) FROM retired_admissions WHERE admission_id = 'work-input'`); n != 1 {
		t.Fatalf("Clear retired %d admissions, want 1", n)
	}
}

// Deleting a session records media candidates from removed inputs across attachments, native text, hosted documents under mediaRoot, and API turns.
func TestDeleteRecordsTheMediaOfRemovedInputs(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	root := t.TempDir()
	hosted := filepath.Join(root, strings.Repeat("a", 64), "notes.pdf")
	session := authoritySession(t, st)
	payload := map[string]any{
		"text":           "look\n[Shared attachment] file: " + hosted + "\n",
		"attachments_v1": map[string]any{"media": []any{map[string]any{"path": "/media/a.png", "sha256": "1"}, "not an object"}},
		"native_text_v1": map[string]any{"media": []any{map[string]any{"sha256": "no path"}, map[string]any{"path": "/media/a.png", "sha256": "2"}}},
		"api_turn_v1":    map[string]any{"media": []any{map[string]any{"path": "/media/b.png"}}},
	}
	stored, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `INSERT INTO admissions (admission_id, request_id, principal_id, session_id, lineage_json, payload_json, payload_digest,
		intent, status, outcome, created_at) VALUES ('media-input', 'hosted:1', 'local:p', ?, '[]', ?, 'd', 'queue', 'terminal', 'completed', 1)`,
		session, string(stored))
	retiringIn(t, st, func(tx *sql.Tx) error {
		_, err := st.deleteInTransaction(ctx, tx, session, root, false, nil)
		return err
	})
	key := func(path string) string {
		sum := sha256.Sum256([]byte(path))
		return hex.EncodeToString(sum[:])
	}
	for path, sum := range map[string]string{"/media/a.png": "1", "/media/b.png": "", hosted: strings.Repeat("a", 64)} {
		value, err := jsonx.DecodeLoose([]byte(fencedText(t, st, `SELECT value_json FROM retired_media WHERE key = ? AND kind = 'media'`, key(path))))
		object, ok := value.(*jsonx.Object)
		if err != nil || !ok || object.Value("path") != path || (sum != "" && object.Value("sha256") != sum) {
			t.Fatalf("media candidate for %s = %s, %v", path, jsonx.Text(value), err)
		}
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM retired_media`); n != 3 {
		t.Fatalf("retired_media count = %d, want 3", n)
	}
}

// Sweeping a hosted input containing a lone surrogate in its document path completes cleanly and records the byte-exact candidate.
func TestSweepRecordsADocumentPathWithALoneSurrogate(t *testing.T) {
	t.Parallel()
	st, l, epoch, first := admOpen(t)
	ctx := t.Context()
	second := authoritySession(t, st)
	root := t.TempDir()
	path := filepath.Join(root, strings.Repeat("c", 64), "report \xed\xb3\x83.pdf")
	for _, in := range []authority.Input{
		admInput(epoch, first, "hosted:room:1", "see"+ledgerHostedLine+path+"\n"),
		admInput(epoch, second, "plain", "fine"),
	} {
		row := admAdmit(t, l, in, true)
		admSettle(t, l, admClaim(t, l, epoch, in.Session, row.ID))
	}
	var swept []string
	retiringIn(t, st, func(tx *sql.Tx) error {
		var err error
		if swept, err = retirePrunable(ctx, tx, []string{first, second}, root, nil); err != nil {
			return err
		}
		return deleteRows(ctx, tx, swept)
	})
	if !slices.Equal(swept, []string{first, second}) {
		t.Fatalf("swept = %v, want [%s %s]", swept, first, second)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM admissions`); n != 0 {
		t.Fatalf("sweep left %d admissions in ledger", n)
	}
	candidates, err := ledger{st}.RetiredCandidates(ctx, authority.CandidateMedia)
	if err != nil || len(candidates) != 1 {
		t.Fatalf("RetiredCandidates() = %v, %v, want 1 candidate", candidates, err)
	}
	sum := sha256.Sum256([]byte(path))
	object, ok := candidates[0].Value.(*jsonx.Object)
	if !ok || candidates[0].Key != hex.EncodeToString(sum[:]) || object.Value("path") != path {
		t.Fatalf("candidate = %s %s, want path %q under digest", candidates[0].Key, jsonx.Text(candidates[0].Value), path)
	}
}

// Deletes record hosted document media candidates only when under the provided media root.
func TestDeleteRecordsTheHostedDocumentsUnderItsMediaRoot(t *testing.T) {
	t.Parallel()
	st, l, epoch, first := admOpen(t)
	ctx := t.Context()
	second := authoritySession(t, st)
	root, other := t.TempDir(), t.TempDir()
	inDigest, outDigest := strings.Repeat("a", 64), strings.Repeat("b", 64)
	inside, outside := filepath.Join(root, inDigest, "doc.pdf"), filepath.Join(other, outDigest, "doc.pdf")
	text := "q" + ledgerHostedLine + inside + "\n" + ledgerHostedLine + outside + "\n"
	for _, session := range []string{first, second} {
		row := admAdmit(t, l, admInput(epoch, session, "hosted:room:1", text), true)
		if _, err := l.Cancel(ctx, epoch, row.ID); err != nil {
			t.Fatalf("Cancel(%s): %v", row.ID, err)
		}
	}
	recorded := func() []string {
		t.Helper()
		listed, err := ledger{st}.RetiredCandidates(ctx, authority.CandidateMedia)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, candidate := range listed {
			object, ok := candidate.Value.(*jsonx.Object)
			if !ok || object.Len() != 2 {
				t.Fatalf("candidate %s = %s, want path and sha256", candidate.Key, jsonx.Text(candidate.Value))
			}
			out = append(out, jsonx.Text(object.Value("path"))+" "+jsonx.Text(object.Value("sha256")))
		}
		slices.Sort(out)
		return out
	}
	for _, step := range []struct {
		session, root string
		want          []string
	}{
		{first, root, []string{inside + " " + inDigest}},
		{second, other, []string{inside + " " + inDigest, outside + " " + outDigest}},
	} {
		retiringIn(t, st, func(tx *sql.Tx) error {
			_, err := st.deleteInTransaction(ctx, tx, step.session, step.root, false, nil)
			return err
		})
		want := slices.Sorted(slices.Values(step.want))
		if got := recorded(); !slices.Equal(got, want) {
			t.Fatalf("after deleting %s under %s: candidates = %q, want %q", step.session, step.root, got, want)
		}
	}
}

// Every deletion and prune path publishes the full deletion fence atomically,
// retiring the ID, dropping routes, retaining tombstones, and blocking late writes.
func TestEveryDeletePublishesTheWholeFence(t *testing.T) {
	t.Parallel()
	unowned := func(t *testing.T, st *store, id string) {
		fencedExec(t, st, `UPDATE sessions SET owner = '' WHERE id = ?`, id)
	}
	for _, c := range []struct {
		name    string
		prepare func(t *testing.T, st *store, id string)
		remove  func(t *testing.T, st *store, epoch authority.Epoch, id string) []string
	}{
		{name: "Delete", remove: func(t *testing.T, st *store, _ authority.Epoch, id string) []string {
			removed, err := st.Delete(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			return removed
		}},
		{name: "DeleteChecked", remove: func(t *testing.T, st *store, _ authority.Epoch, id string) []string {
			removed, err := st.DeleteChecked(t.Context(), id, sessions.DeleteCheck{Targets: []string{id}})
			if err != nil {
				t.Fatal(err)
			}
			return removed
		}},
		{name: "DeleteIfEmpty", remove: func(t *testing.T, st *store, _ authority.Epoch, id string) []string {
			removed, err := st.DeleteIfEmpty(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			return removed
		}},
		{name: "Clear", remove: func(t *testing.T, st *store, _ authority.Epoch, id string) []string {
			if err := st.Clear(t.Context(), "default"); err != nil {
				t.Fatal(err)
			}
			return []string{id}
		}},
		{name: "runtime delete", remove: func(t *testing.T, st *store, epoch authority.Epoch, id string) []string {
			out := mutNow(t, st, epoch, id, "req-delete", authority.Delete{})
			if out.Gone == nil {
				t.Fatalf("runtime delete = %+v, want Gone event", out)
			}
			return out.Gone.Sessions
		}},
		{name: "prune sweep", prepare: unowned, remove: func(t *testing.T, st *store, _ authority.Epoch, id string) []string {
			out, err := st.Prune(t.Context(), pruneAll())
			if err != nil {
				t.Fatal(err)
			}
			return answeredIDs(out)
		}},
		{name: "filter prune", prepare: unowned, remove: func(t *testing.T, st *store, _ authority.Epoch, id string) []string {
			out, err := st.Prune(t.Context(), &sessionsv1.PruneRequest{Filter: &sessionsv1.Filter{Ids: []string{id}}})
			if err != nil {
				t.Fatal(err)
			}
			return answeredIDs(out)
		}},
		{name: "empty session sweep", prepare: func(t *testing.T, st *store, id string) {
			fencedExec(t, st, `UPDATE sessions SET surface = ?, started_at = ?, ended_at = ? WHERE id = ?`, ghostSurface, now()-3*86400,
				now()-2*86400, id)
		}, remove: func(t *testing.T, st *store, _ authority.Epoch, id string) []string {
			found, err := st.sweepEmpty(t.Context(), "", false)
			if err != nil {
				t.Fatal(err)
			}
			return found.Ghosts
		}},
		{name: "never-active prune", prepare: func(t *testing.T, st *store, id string) {
			fencedExec(t, st, `UPDATE sessions SET session_key = 'agent:main:chatapp:dm:fence', started_at = ?, last_activity_at = NULL
				WHERE id = ?`, now()-45*orphanDay, id)
		}, remove: func(t *testing.T, st *store, _ authority.Epoch, id string) []string {
			days := float64(orphanAge) / float64(neverActiveDay)
			pruned, err := st.PruneGuarded(t.Context(), &sessionsv1.PruneRequest{NeverActiveDays: &days}, nil)
			if err != nil {
				t.Fatal(err)
			}
			return pruned.GetDeletedIds()
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, l, epoch, id := admOpen(t)
			ctx := t.Context()
			if err := st.SetRoute(ctx, "fence", "route:"+id, `{"session_id":"`+id+`"}`); err != nil {
				t.Fatal(err)
			}
			admission := settledInput(t, st, l, epoch, id, "once", now())
			if c.prepare != nil {
				c.prepare(t, st, id)
			}
			if removed := c.remove(t, st, epoch, id); !slices.Equal(removed, []string{id}) {
				t.Fatalf("delete removed %v, want [%s]", removed, id)
			}
			if _, err := st.Get(ctx, id); !errors.Is(err, sessions.ErrNotFound) {
				t.Fatalf("deleted session still readable: %v", err)
			}
			retiredAs(t, st, id, true)
			if routes, err := st.Routes(ctx, "fence"); err != nil || len(routes) != 0 {
				t.Fatalf("remaining routes = %v, %v", routes, err)
			}
			again, created, err := l.Admit(ctx, admInput(epoch, id, "once", "ask once"))
			if err != nil || created || again.ID != admission || again.Status != authority.AdmissionTerminal || again.Retired.IsZero() {
				t.Fatalf("exact retry = %+v, %v, %v, want tombstone %s", again, created, err, admission)
			}
			var retired *fault.Retired
			if err := st.AuxiliaryUsage(ctx, id, "vision", auxCall(routeA, 1, 0, 1, 0)); !errors.As(err, &retired) {
				t.Fatalf("late usage write = %v, want *fault.Retired", err)
			}
			if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE id = ?`, id); n != 0 {
				t.Fatalf("late usage write recreated deleted session row")
			}
		})
	}
}

// Removing expired tombstones drops retired admission rows past the horizon while preserving permanent delete markers.
func TestReapedTombstonesLeaveTheDeletedIDsFenced(t *testing.T) {
	t.Parallel()
	st, l, epoch, old := admOpen(t)
	ctx := t.Context()
	young := authoritySession(t, st)
	oldInput := settledInput(t, st, l, epoch, old, "r", now())
	youngInput := settledInput(t, st, l, epoch, young, "r", now())
	walkSession(t, st, "root", "", "", sessions.EndCompression)
	walkSession(t, st, "tip", "root", sessions.RelationContinuation, "")
	walkSession(t, st, "branch", "tip", sessions.RelationBranch, "")
	ledgerInsert(t, st, "root-turn", "root", "[]", "terminal", "completed", int64(epoch), int64(1))
	for id, want := range map[string][]string{old: {old}, young: {young}, "root": {"root", "tip"}} {
		if removed, err := st.Delete(ctx, id); err != nil || !slices.Equal(removed, want) {
			t.Fatalf("Delete(%s) = %v, %v, want %v", id, removed, err, want)
		}
	}
	// Backdate retirement timestamps for the first session and compressed root to eight days ago.
	fencedExec(t, st, `UPDATE retired_admissions SET retired_at = ? WHERE session_id IN (?, 'root')`, beyondHorizon(), old)
	fencedExec(t, st, `UPDATE retired_sessions SET retired_at = ? WHERE session_id IN (?, 'root', 'tip')`, beyondHorizon(), old)
	retiringIn(t, st, func(tx *sql.Tx) error { return pruneTombstones(ctx, tx) })
	if got := fencedText(t, st, `SELECT group_concat(admission_id, ' ') FROM retired_admissions`); got != youngInput {
		t.Fatalf("remaining tombstones = %s, want %s", got, youngInput)
	}
	_, _, err := l.Admit(ctx, admInput(epoch, old, "r", "ask r"))
	refusedWith(t, err, fault.ReasonNotFound, "expired retry of "+oldInput)
	again, created, err := l.Admit(ctx, admInput(epoch, young, "r", "ask r"))
	if err != nil || created || again.ID != youngInput || again.Retired.IsZero() {
		t.Fatalf("in-horizon retry = %+v, %v, %v", again, created, err)
	}
	found, err := l.SettledResult(ctx, youngInput, nil)
	if err != nil || found == nil {
		t.Fatalf("SettledResult() = %+v, %v", found, err)
	}
	if inner, _ := found.Result.Value("result").(*jsonx.Object); inner.Value("final_response") != "reply to r" {
		t.Fatalf("retired result = %s, want reply", jsonx.Text(found.Result))
	}
	for _, id := range []string{old, "root", "tip"} {
		retiredAs(t, st, id, true)
		var retired *fault.Retired
		if _, err := st.CreateExclusive(ctx, &sessionsv1.Session{Id: id, Profile: "default", Source: "cli"}, ""); !errors.As(err, &retired) {
			t.Fatalf("create deleted ID %s = %v", id, err)
		}
		if err := st.AuxiliaryUsage(ctx, id, "vision", auxCall(routeA, 1, 0, 1, 0)); !errors.As(err, &retired) {
			t.Fatalf("late usage write for %s = %v", id, err)
		}
	}
	if _, err := st.Get(ctx, "branch"); err != nil {
		t.Fatalf("branch missing: %v", err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE id = 'branch' AND parent_session_id IS NULL AND relation = ?`,
		sessions.RelationBranch); n != 1 {
		t.Fatalf("branch retained parent or lost relation")
	}
}

// Malformed routes or local receipts on unrelated sessions do not block Delete, runtime delete, or prune sweeps.
func TestUnrelatedMalformedRowsNeverStopADelete(t *testing.T) {
	t.Parallel()
	for _, remove := range []string{"Delete", "runtime delete", "prune sweep"} {
		t.Run(remove, func(t *testing.T) {
			st, _ := openTestStore(t, t.TempDir())
			ctx := t.Context()
			epoch := begunEpoch(t, st, "retire")
			target := authoritySession(t, st)
			for key, entry := range map[string]string{"other-list": `[]`, "other-number": `{"session_id":7}`} {
				if err := st.SetRoute(ctx, "", key, entry); err != nil {
					t.Fatal(err)
				}
			}
			retiredSession(t, st, "other-a", "tui")
			retiredSession(t, st, "other-b", "tui")
			// Pin unrelated sessions so prune skips them and only malformed rows remain in scope.
			fencedExec(t, st, `UPDATE sessions SET pinned = 1 WHERE id IN ('other-a', 'other-b')`)
			fencedExec(t, st, `INSERT INTO session_receipts (session_id, profile, principal_id, request_id, route, target_id, entry_json, policy_json,
				lineage_json, created_at) VALUES ('other-a', 'default', 'local:p', 'a', 'route:a', 'other-a', '[]', '[]', '{"entry": []}', 1),
				('other-b', 'default', 'local:p', 'b', 'route:b', 'other-b', '{"entry": []}', '{}', '{bad', 1)`)
			unrelated := `SELECT group_concat(line, '|') FROM (SELECT scope || ':' || session_key || ':' || entry_json AS line FROM gateway_routing
				UNION ALL SELECT session_id || ':' || target_id || ':' || entry_json || ':' || lineage_json FROM session_receipts ORDER BY 1)`
			before := fencedText(t, st, unrelated)
			var removed []string
			switch remove {
			case "Delete":
				var err error
				if removed, err = st.Delete(ctx, target); err != nil {
					t.Fatal(err)
				}
			case "runtime delete":
				removed = mutNow(t, st, epoch, target, "req-delete", authority.Delete{}).Gone.Sessions
			default:
				fencedExec(t, st, `UPDATE sessions SET owner = '' WHERE id = ?`, target)
				out, err := st.Prune(ctx, pruneAll())
				if err != nil {
					t.Fatal(err)
				}
				removed = answeredIDs(out)
			}
			if !slices.Equal(removed, []string{target}) {
				t.Fatalf("delete removed %v, want [%s]", removed, target)
			}
			retiredAs(t, st, target, true)
			stillThere(t, st, "sessions with malformed rows", "other-a", "other-b")
			if after := fencedText(t, st, unrelated); after != before {
				t.Fatalf("unrelated rows = %s after delete, want %s", after, before)
			}
		})
	}
}

// liveWork seeks only the (session_id, status) indexes on admissions and worker_executions without scanning finished history.
func TestLiveWorkProbeSeeksOnlyLiveRows(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	for _, queued := range []bool{true, false} {
		trace := &lineageTrace{db: readDB(t, st)}
		if work, err := liveWork(t.Context(), trace, "s", queued); err != nil || len(work) != 0 {
			t.Fatalf("liveWork(queued %v) = %v, %v, want no live work", queued, work, err)
		}
		if len(trace.seen) != 1 {
			t.Fatalf("liveWork(queued %v) ran %d statements, want one", queued, len(trace.seen))
		}
		steps := localPlanSteps(t, st, trace.seen[0].query, trace.seen[0].args...)
		for _, table := range []string{"admissions", "worker_executions"} {
			if !slices.ContainsFunc(steps, func(step string) bool {
				return strings.Contains(step, "SEARCH "+table+" ") && strings.Contains(step, "(session_id=? AND status=?)")
			}) {
				t.Errorf("liveWork(queued=%v) plan = %s, want index seek on %s(session_id, status)", queued, strings.Join(steps, "; "),
					table)
			}
		}
	}
}

// Runtime delete is atomic: a failed receipt insert rolls back all tombstones and
// preserves the session, while a subsequent retry succeeds cleanly.
func TestRuntimeDeleteIsOneWrite(t *testing.T) {
	t.Parallel()
	st, l, epoch, id := admOpen(t)
	ctx := t.Context()
	input := settledInput(t, st, l, epoch, id, "once", now())
	endsWorker(t, st, "worker", id, "terminal")
	fencedExec(t, st, `INSERT INTO worker_receipts (execution_id, sequence, payload_digest, result_json) VALUES ('worker', 1, 'append-digest',
		'{"count":1}')`)
	revision, generation := mutCounters(t, st, id)
	fencedExec(t, st, `CREATE TRIGGER retire_receipt_refused BEFORE INSERT ON mutation_receipts BEGIN SELECT RAISE(ABORT, 'receipt refused'); END`)
	if _, err := mutSend(t, st, epoch, id, "req-delete", revision, generation, authority.Delete{}); !errors.Is(err, fault.ErrPermanent) {
		t.Fatalf("delete with failed receipt insert = %v", err)
	}
	stillThere(t, st, "delete with failed receipt", id)
	if got := admStatus(t, st, input); got != "terminal:completed" {
		t.Fatalf("admission status after failed delete = %s", got)
	}
	if n := readCount(t, st, `SELECT (SELECT COUNT(*) FROM retired_admissions) + (SELECT COUNT(*) FROM retired_workers) +
		(SELECT COUNT(*) FROM worker_receipts WHERE execution_id = 'worker')`); n != 1 {
		t.Fatalf("failed delete left %d tombstone/receipt rows, want 1", n)
	}
	fencedExec(t, st, `DROP TRIGGER retire_receipt_refused`)
	out, err := mutSend(t, st, epoch, id, "req-delete", revision, generation, authority.Delete{})
	if err != nil {
		t.Fatal(err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM pragma_foreign_key_check`); n != 0 {
		t.Fatalf("delete left %d foreign key violations", n)
	}
	if n := readCount(t, st, `SELECT (SELECT COUNT(*) FROM admissions) + (SELECT COUNT(*) FROM worker_executions) +
		(SELECT COUNT(*) FROM worker_receipts)`); n != 0 {
		t.Fatalf("delete left %d live ledger/worker rows", n)
	}
	replay, err := mutSend(t, st, epoch, id, "req-delete", revision, generation, authority.Delete{})
	if err != nil || !replay.Replayed || !jsonx.Equal(replay.Result, out.Result) {
		t.Fatalf("replayed delete = %+v, %v, want %v", replay, err, out.Result)
	}
	again, created, err := l.Admit(ctx, admInput(epoch, id, "once", "ask once"))
	if err != nil || created || again.ID != input || again.Status != authority.AdmissionTerminal || len(again.Payload.Keys()) != 0 {
		t.Fatalf("replayed admission = %+v, %v, %v, want tombstone without payload", again, created, err)
	}
	for what, c := range map[string]struct {
		in     authority.Input
		reason string
	}{
		"changed payload": {admInput(epoch, id, "once", "changed"), fault.ReasonAdmissionConflict},
		"other principal": {authority.Input{Epoch: epoch, Principal: "local:foreign", Session: id, Request: "once",
			Payload: map[string]any{"text": "ask once"}}, fault.ReasonNotFound},
		"new request ID": {admInput(epoch, id, "fresh", "ask once"), fault.ReasonNotFound},
	} {
		_, _, err := l.Admit(ctx, c.in)
		refusedWith(t, err, c.reason, c.in.Request+" ("+what+")")
	}
	at := workers.Ident{Epoch: epoch, Execution: "worker", Session: id, Generation: 1, Sequence: 2}
	if _, err := (executions{st}).Persist(ctx, at, workers.OpFinish, json.RawMessage(`{}`)); err == nil {
		t.Fatal("late worker execution write unexpectedly succeeded on deleted session")
	}
	if n := readCount(t, st, `SELECT (SELECT COUNT(*) FROM worker_executions) + (SELECT COUNT(*) FROM worker_receipts) +
		(SELECT COUNT(*) FROM sessions WHERE id = ?)`, id); n != 0 {
		t.Fatalf("late worker execution write restored %d rows", n)
	}
}

// TestResolveUnknownRetiresWorkerAndAllowsDeletingArchivedSession reproduces deleting an archived session left with an
// unknown admission and unknown worker execution from an earlier process epoch.
func TestResolveUnknownRetiresWorkerAndAllowsDeletingArchivedSession(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()

	id := authoritySession(t, st)
	fencedExec(t, st, `UPDATE sessions SET archived = 1 WHERE id = ?`, id)
	ledgerInsert(t, st, "adm-lost", id, `["`+id+`"]`, "unknown", "", int64(1), int64(1))
	endsWorker(t, st, "admission-worker:adm-lost", id, "unknown")

	// Direct delete refuses until the unknown execution is resolved.
	if _, err := st.Delete(ctx, id); err == nil {
		t.Fatal("Delete succeeded with unknown admission and worker, want unknown_execution refusal")
	} else {
		refusedWith(t, err, fault.ReasonUnknownExecution, "archived unknown turn")
	}

	// Resolve finds the archived session by ID and ResolveUnknown under a newer epoch retires both admission and worker.
	resolved, err := st.Resolve(ctx, "default", id)
	if err != nil || resolved.GetId() != id || !resolved.GetArchived() {
		t.Fatalf("Resolve(archived) = %+v, %v, want archived session %s", resolved, err, id)
	}
	if _, err := st.Epochs().BeginEpoch(ctx, "first"); err != nil {
		t.Fatal(err)
	}
	epoch2, err := st.Epochs().BeginEpoch(ctx, "restart")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Ledger().ResolveUnknown(ctx, epoch2, "adm-lost", 1, "", nil); err != nil {
		t.Fatalf("ResolveUnknown on archived session failed: %v", err)
	}

	// Reading the updated fences and deleting via the runtime mutator permanently removes the archived session.
	refreshed, err := st.Resolve(ctx, "default", id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mutSend(t, st, epoch2, id, "req-delete-archived",
		authority.Revision(refreshed.GetRuntimeRevision()), authority.Generation(refreshed.GetRuntimeGeneration()),
		authority.Delete{}); err != nil {
		t.Fatalf("Delete after ResolveUnknown failed: %v", err)
	}
	goneForGood(t, st, "archived session deleted after ResolveUnknown", id)
	if n := readCount(t, st, `SELECT (SELECT COUNT(*) FROM admissions WHERE session_id = ?1) +
		(SELECT COUNT(*) FROM worker_executions WHERE session_id = ?1)`, id); n != 0 {
		t.Fatalf("delete left %d live admission/worker rows", n)
	}
}
