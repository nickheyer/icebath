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

// retiredExpires returns the expires flag of the marker of the id as text, empty when the id has no marker
func retiredExpires(t *testing.T, st *store, id string) string {
	t.Helper()
	if readCount(t, st, `SELECT COUNT(*) FROM retired_sessions WHERE session_id = ?`, id) == 0 {
		return ""
	}
	return fencedText(t, st, `SELECT expires FROM retired_sessions WHERE session_id = ?`, id)
}

// stillThere fails the test unless every session reads back from Get and carries no retirement marker
func stillThere(t *testing.T, st *store, what string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if _, err := st.Get(t.Context(), id); err != nil {
			t.Fatalf("%s: the session %s is gone: %v", what, id, err)
		}
		if marker := retiredExpires(t, st, id); marker != "" {
			t.Fatalf("%s: the session %s carries a retirement marker", what, id)
		}
	}
}

// goneForGood fails the test unless no session reads back from Get and each id carries the marker of a user's delete
func goneForGood(t *testing.T, st *store, what string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if _, err := st.Get(t.Context(), id); !errors.Is(err, sessions.ErrNotFound) {
			t.Fatalf("%s: the session %s still reads back: %v", what, id, err)
		}
		if marker := retiredExpires(t, st, id); marker != "0" {
			t.Fatalf("%s: the marker of %s is %q, want a user's delete", what, id, marker)
		}
		retiredAs(t, st, id, true)
	}
}

// retiringIn runs fn inside one write of the store and fails the test when the write fails
func retiringIn(t *testing.T, st *store, fn func(tx *sql.Tx) error) {
	t.Helper()
	if err := st.write(t.Context(), fn); err != nil {
		t.Fatal(err)
	}
}

// retiredSession inserts a session with the source, whose surface is the source too
func retiredSession(t *testing.T, st *store, id, source string) {
	t.Helper()
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES (?, 'default', ?, ?, 1)`, id, source, source)
}

// A delete refuses while a session it removes has live work: a queued, started or unknown input or a registered, running or unknown
// execution, on the session itself or on a subagent session the walk reaches. Work of unknown outcome refuses unknown_execution and any
// other work session_busy, and nothing is removed or retired. Once the work settled the same delete goes through and keeps a settled copy
// of each record (upstream retire_terminal_receipts and require_idle; defect 7.8)
func TestDeleteRefusesLiveWork(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	for _, c := range []struct {
		name, admission, worker, reason string
	}{
		{"a queued input", "queued", "", fault.ReasonSessionBusy},
		{"a started input", "started", "", fault.ReasonSessionBusy},
		{"an input of unknown outcome", "unknown", "", fault.ReasonUnknownExecution},
		{"a registered execution", "", "registered", fault.ReasonSessionBusy},
		{"a running execution", "", "running", fault.ReasonSessionBusy},
		{"an execution of unknown outcome", "", "unknown", fault.ReasonUnknownExecution},
		{"a queued input beside an execution of unknown outcome", "queued", "unknown", fault.ReasonUnknownExecution},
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
			t.Fatalf("%s: the refused delete removed %v", c.name, removed)
		}
		stillThere(t, st, c.name, root, sub)
		fencedExec(t, st, `UPDATE admissions SET status = 'terminal', outcome = 'cancelled', settled_at = 1 WHERE session_id = ?`, sub)
		fencedExec(t, st, `UPDATE worker_executions SET status = 'terminal' WHERE session_id = ?`, sub)
		if removed, err := st.Delete(ctx, root); err != nil || !slices.Equal(removed, []string{root, sub}) {
			t.Fatalf("%s: the delete after the work settled removed %v: %v", c.name, removed, err)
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
			t.Fatalf("%s: %d inputs were kept, want %d", c.name, n, admitted)
		}
		if n := readCount(t, st, `SELECT COUNT(*) FROM retired_workers WHERE session_id = ?`, sub); n != worked {
			t.Fatalf("%s: %d executions were kept, want %d", c.name, n, worked)
		}
		if n := readCount(t, st, `SELECT (SELECT COUNT(*) FROM admissions WHERE session_id = ?1) + (SELECT COUNT(*) FROM worker_executions
			WHERE session_id = ?1)`, sub); n != 0 {
			t.Fatalf("%s: %d ledger rows of the deleted session stayed", c.name, n)
		}
	}
}

// A delete keeps what an exact retry reads and drops what the user wrote: the settled input moves to the tombstones without its payload
// and lineage and with its result compacted to the reply, the outcome flags and the usage, so the same input sent again answers the same,
// another request id is refused as not_found and another payload as admission_conflict; each ended execution keeps the digests of its
// receipts and only the result of its finish, so an execution that settled without a finish keeps no result at all; the change receipts
// that name the session, by the session they were made to, the session of their result, the session of the message a rewind targeted, the
// target or the target before, keep their ids and lose the title, the summary and the target message, also a receipt holding a number
// JSON has no form for; no copy of what the user wrote or read stays in any tombstone or receipt; and the id is never created again
// (upstream retire_terminal_receipts, _compact_result, retire_mutation_receipts; test_settled_result_survives_retirement,
// test_deleting_a_session_drops_transcript_copies_from_its_terminal_results, test_retirement_drops_the_turn_user_row_copy,
// test_deleted_history_is_not_recoverable_from_worker_or_mutation_receipts,
// test_mutation_receipts_naming_a_deleted_physical_target_drop_its_text)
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
		"naming":  `{"digest":"d2","result":{"session_id":"` + other + `","target_session_id":"` + session + `","summary":"what was said"}}`,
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
	goneForGood(t, st, "the delete", session)
	expiringAre(t, st, []string{session})
	kept, err := l.Get(ctx, id)
	if err != nil || kept == nil || kept.Retired.IsZero() || kept.Status != authority.AdmissionTerminal || len(kept.Payload.Keys()) != 0 {
		t.Fatalf("the kept input reads %+v, %v", kept, err)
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
		t.Fatalf("the kept result is %s, want the reply, the flags and the usage without the transcript", jsonx.Text(found.Result))
	}
	for _, key := range []string{"last_reasoning", "tools", "_turn_user_row"} {
		if _, held := inner.Get(key); held {
			t.Fatalf("the kept result holds %s: %s", key, jsonx.Text(found.Result))
		}
	}
	again, created, err := l.Admit(ctx, admInput(epoch, session, "r1", "ask r1"))
	if err != nil || created || again.ID != id || again.Retired.IsZero() {
		t.Fatalf("the exact retry answered %+v, %v, %v", again, created, err)
	}
	_, _, err = l.Admit(ctx, admInput(epoch, session, "r2", "ask r2"))
	refusedWith(t, err, fault.ReasonNotFound, "an input under a new request id")
	_, _, err = l.Admit(ctx, admInput(epoch, session, "r1", "another text"))
	refusedWith(t, err, fault.ReasonAdmissionConflict, "another input under the spent request id")
	var receipts []keptReceipt
	if err := json.Unmarshal([]byte(fencedText(t, st, `SELECT receipts_json FROM retired_workers WHERE execution_id = 'exec-1'`)), &receipts); err != nil {
		t.Fatal(err)
	}
	if len(receipts) != 2 || receipts[0].Sequence != 1 || receipts[0].Digest != "read-digest" || receipts[0].Result != nil ||
		receipts[1].Digest != closing || receipts[1].Result == nil || *receipts[1].Result != `{"status":"terminal"}` {
		t.Fatalf("the kept receipts are %+v", receipts)
	}
	if got := fencedText(t, st, `SELECT session_id || ' ' || kind || ' ' || last_sequence FROM retired_workers WHERE execution_id = 'exec-1'`); got !=
		session+" compute 0" {
		t.Fatalf("the kept execution reads %s", got)
	}
	receipts = nil
	if err := json.Unmarshal([]byte(fencedText(t, st, `SELECT receipts_json FROM retired_workers WHERE execution_id = 'exec-2'`)), &receipts); err != nil {
		t.Fatal(err)
	}
	if len(receipts) != 1 || receipts[0].Sequence != 1 || receipts[0].Digest != "history-digest" || receipts[0].Result != nil {
		t.Fatalf("the kept receipts of the execution that settled without a finish are %+v", receipts)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM worker_receipts WHERE execution_id IN ('exec-1', 'exec-2')`); n != 0 {
		t.Fatalf("%d receipts of the deleted session stayed", n)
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
			t.Fatalf("the change receipt %s reads %s, want %s", fingerprint, jsonx.Text(stored), want)
		}
	}
	if got, want := fencedText(t, st, `SELECT receipt_json FROM mutation_receipts WHERE fingerprint = 'loose'`),
		`{"digest":"d7","result":{"ratio":NaN,"session_id":"`+other+`","summary":null}}`; got != want {
		t.Fatalf("the change receipt with a number JSON has no form for reads %s, want %s", got, want)
	}
	retained := fencedText(t, st, `SELECT COALESCE((SELECT group_concat(COALESCE(result_json, ''), ' ') FROM retired_admissions), '') || ' ' ||
		COALESCE((SELECT group_concat(receipts_json, ' ') FROM retired_workers), '') || ' ' ||
		COALESCE((SELECT group_concat(receipt_json, ' ') FROM mutation_receipts), '')`)
	for _, words := range []string{"ask r1", "weighing", "a private line", "a failed turn line", "a private title", "what was said",
		"a rewound line", "an old title", "a summary", "a loose summary"} {
		if strings.Contains(retained, words) {
			t.Fatalf("the records the delete kept still hold %q: %s", words, retained)
		}
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key IN (?, ?, ?)`, closePrefix+session, deferredPrefix+session,
		adoptedPrefix+session); n != 0 {
		t.Fatalf("%d records kept under the deleted id stayed", n)
	}
	var retired *fault.Retired
	if _, err := st.CreateExclusive(ctx, &sessionsv1.Session{Id: session, Profile: "default", Source: "cli"}, ""); !errors.As(err, &retired) {
		t.Fatalf("a create of the deleted id answered %v", err)
	}
}

// A delete drops every route, in any scope, that names a removed session, and keeps the routes of other sessions. A later save of a
// route to the deleted id writes nothing, because the marker fences it (rulings 3.9 and 3.30; defect 7.9)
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
		t.Fatalf("the routes of scope one are %v, %v", one, err)
	}
	two, err := st.Routes(ctx, "two")
	if err != nil || len(two) != 0 {
		t.Fatalf("the routes of scope two are %v, %v", two, err)
	}
	if err := st.SetRoute(ctx, "one", "chat-new", entry(root)); err != nil {
		t.Fatal(err)
	}
	if one, err := st.Routes(ctx, "one"); err != nil || len(one) != 1 {
		t.Fatalf("a save of a route to the deleted id left %v, %v", one, err)
	}
}

// The reaper deletes what aged past the retry horizon: the kept inputs and executions, the markers of sweeps, the retired epochs and the
// change receipts of sessions that are gone and whose retirement aged too. A user's delete keeps its marker for good, and a live epoch, a
// change receipt of a live session and anything younger than the horizon stay. Each tombstone table is reaped through its index on the
// retirement time (upstream prune_retired_tombstones; test_a_swept_session_fence_ages_out_at_the_horizon,
// test_a_deleted_session_is_never_recreated_after_the_horizon)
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

// A session in use goes through the fenced delete when its discard is asked: a session with a settled input and a subagent session, a
// session with an ended execution and a session that holds a local receipt are each removed with their ids retired for good, and a
// create of one of the ids is refused as session_deleted (upstream discard_unadmitted_session;
// test_discard_with_terminal_admission_deletes_and_retires)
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
		goneForGood(t, st, "the discard of "+id, want...)
		var retired *fault.Retired
		_, err = st.CreateExclusive(ctx, &sessionsv1.Session{Id: id, Profile: "default", Source: "cli"}, "")
		if !errors.As(err, &retired) {
			t.Fatalf("a create of the discarded id %s answered %v", id, err)
		}
		refusedWith(t, err, fault.ReasonSessionDeleted, "a create of "+id)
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

// A marker is never shortened: a sweep over the marker of a user's delete leaves it as it was, a sweep over a sweep's marker starts its
// horizon again, and a user's delete makes a sweep's marker permanent (upstream _mark_retired;
// test_a_permanent_marker_an_earlier_release_wrote_for_a_swept_api_session_stays)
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

// The sweep form fences only what it can remove now: a session with live work is skipped, and so is every session of a local
// conversation while one of its sessions has live work or is not swept with it. keep narrows the set until a pass keeps every session it
// is given, each conversation whole. A swept session's marker ages out, except the marker of an id a door derived: a session of a Bot
// Session or an A2A conversation, a hosted room member and an API session of a later generation; a caller-named API id ages out like any
// other (upstream retire_prunable; test_a_swept_api_session_keeps_its_fence_only_when_a_door_derived_its_id)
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
		t.Fatalf("the sweep fenced %v, want %v", fenced, want)
	}
	if len(keeps) != 2 || !slices.Equal(keeps[1], []string{"idle", "bot", "room_1", "api-0123456789abcdef", "user-42"}) {
		t.Fatalf("keep was asked %v, want a second pass over what the first kept whole", keeps)
	}
	for id, want := range map[string]string{"idle": "1", "user-42": "1", "bot": "0", "room_1": "0", "api-0123456789abcdef": "0", "busy": "",
		split: "", "split-tip": "", "dropped": "", "pair-a": "", "pair-b": ""} {
		if got := retiredExpires(t, st, id); got != want {
			t.Errorf("the marker of %s is %q, want %q", id, got, want)
		}
	}
	retiringIn(t, st, func(tx *sql.Tx) error {
		var err error
		fenced, err = retirePrunable(ctx, tx, []string{"split-tip", split}, "", nil)
		return err
	})
	if !slices.Equal(fenced, []string{"split-tip", split}) {
		t.Fatalf("a sweep of the whole conversation fenced %v", fenced)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM session_receipts WHERE session_id = ?`, split); n != 0 {
		t.Fatalf("the receipt of the swept conversation stayed")
	}
	// Past the horizon the reaper takes a sweep's marker, so the id is free again, and the marker of an id a door derived stays
	fencedExec(t, st, `UPDATE retired_sessions SET retired_at = ?`, beyondHorizon())
	retiringIn(t, st, func(tx *sql.Tx) error { return pruneTombstones(ctx, tx) })
	for id, want := range map[string]bool{"idle": false, "user-42": false, split: false, "split-tip": false, "bot": true, "room_1": true,
		"api-0123456789abcdef": true} {
		retiredAs(t, st, id, want)
	}
}

// DeleteIfEmpty removes a session with no title, no message and no child whose conversation is the session alone, with a marker that ages
// out, so the id can be used again after the retry horizon. A titled session, one with a message, one with a child, a segment of a local
// conversation, one under a live turn lease and a missing id are left as they are, and an empty session with a queued input refuses as
// session_busy (upstream delete_session_if_empty; test_a_swept_session_fence_ages_out_at_the_horizon)
func TestDeleteIfEmptyRemovesOnlyAnUnusedSession(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	empty := authoritySession(t, st)
	if removed, err := st.DeleteIfEmpty(ctx, empty); err != nil || !slices.Equal(removed, []string{empty}) {
		t.Fatalf("DeleteIfEmpty(empty) = %v, %v", removed, err)
	}
	if _, err := st.Get(ctx, empty); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("the empty session still reads back: %v", err)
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
	stillThere(t, st, "the sessions in use", titled, messaged, parent, leased, "segment-tip")
	waiting := authoritySession(t, st)
	ledgerInsert(t, st, "waiting-input", waiting, "[]", "queued", "", nil, nil)
	_, err := st.DeleteIfEmpty(ctx, waiting)
	refusedWith(t, err, fault.ReasonSessionBusy, "an empty session with a queued input")
	stillThere(t, st, "the session with a queued input", waiting)
}

// DeleteChecked deletes only what the caller saw: ids that differ from the walk, in any order, or a session whose transcript mark moved
// delete nothing. A session the check covers outside the walk is checked and kept. With Guarded a live turn lease or summary lock on any
// session the delete removes refuses with the write guard on the session asked for; without it the delete refuses as Delete does. A
// missing session gives an empty list when the caller saw ids and not_found otherwise (upstream delete_session with expected ids and the
// display snapshot; test_a_live_lease_anywhere_in_the_cascade_refuses_the_guarded_delete, test_a_display_drift_after_capture_fails_closed,
// test_the_guarded_delete_of_an_unknown_id_removes_nothing)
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
		t.Fatalf("a check that missed the subagent removed %v, %v", removed, err)
	}
	before := seen(root, other)
	fencedExec(t, st, `INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES (?, 'user', 'late', 1, 'late-1')`, root)
	if removed, err := st.DeleteChecked(ctx, root, sessions.DeleteCheck{Targets: []string{sub, root}, Seen: before}); err != nil || len(removed) != 0 {
		t.Fatalf("a check whose transcript moved removed %v, %v", removed, err)
	}
	stillThere(t, st, "the refused checks", root, sub, other)
	conversation := fencedText(t, st, `SELECT COALESCE(NULLIF(conversation_id, ''), id) FROM sessions WHERE id = ?`, sub)
	fencedExec(t, st, `INSERT INTO session_turn_leases (conversation_id, holder, acquired_at, expires_at) VALUES (?, 'live', 1, ?)`, conversation,
		now()+3600)
	var guarded *fault.Conflict
	_, err := st.DeleteChecked(ctx, root, sessions.DeleteCheck{Guarded: true})
	if !errors.Is(err, fault.ErrWriteGuarded) || !errors.As(err, &guarded) || guarded.ID != root {
		t.Fatalf("a guarded delete over a leased subagent answered %v", err)
	}
	if _, err := st.DeleteChecked(ctx, root, sessions.DeleteCheck{}); !errors.Is(err, fault.ErrTurnLeaseLost) {
		t.Fatalf("an unguarded delete over a leased subagent answered %v", err)
	}
	stillThere(t, st, "the leased delete", root, sub)
	fencedExec(t, st, `DELETE FROM session_turn_leases WHERE conversation_id = ?`, conversation)
	removed, err := st.DeleteChecked(ctx, root, sessions.DeleteCheck{Targets: []string{sub, root, sub}, Seen: seen(root, other), Guarded: true})
	if err != nil || !slices.Equal(removed, []string{root, sub}) {
		t.Fatalf("the matching check removed %v, %v", removed, err)
	}
	goneForGood(t, st, "the matching check", root, sub)
	stillThere(t, st, "the covered session", other)
	if removed, err := st.DeleteChecked(ctx, root, sessions.DeleteCheck{Targets: []string{root}}); err != nil || len(removed) != 0 {
		t.Fatalf("a check of a missing session that saw ids answered %v, %v", removed, err)
	}
	if _, err := st.DeleteChecked(ctx, root, sessions.DeleteCheck{}); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("a check of a missing session answered %v", err)
	}
}

// The record an earlier delete kept is never replaced: a delete of a session whose execution or input reuses the id of a kept one within
// the retry horizon fails as a permanent store error and changes nothing, also when tried again, and once the kept record aged past the
// horizon the delete goes through (upstream test_worker_tombstone_collision_rolls_back_retirement)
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
			t.Fatalf("a delete over a kept execution id answered %v", err)
		}
		stillThere(t, st, "the refused delete", second)
		if n := readCount(t, st, `SELECT COUNT(*) FROM worker_receipts WHERE execution_id = 'worker'`); n != 1 {
			t.Fatalf("the refused delete left %d receipts", n)
		}
	}
	fencedExec(t, st, `UPDATE retired_workers SET retired_at = ? WHERE execution_id = 'worker'`, beyondHorizon())
	if _, err := st.Delete(ctx, second); err != nil {
		t.Fatalf("a delete once the kept record aged: %v", err)
	}
	if got := fencedText(t, st, `SELECT session_id FROM retired_workers WHERE execution_id = 'worker'`); got != second {
		t.Fatalf("the kept execution names %s, want %s", got, second)
	}
	again := authoritySession(t, st)
	ledgerInsert(t, st, "input", again, "[]", "terminal", "completed", int64(1), int64(1))
	if _, err := st.Delete(ctx, again); err != nil {
		t.Fatal(err)
	}
	retiredSession(t, st, again, "app")
	ledgerInsert(t, st, "input", again, "[]", "terminal", "completed", int64(1), int64(1))
	if _, err := st.Delete(ctx, again); !errors.Is(err, fault.ErrPermanent) {
		t.Fatalf("a delete over a kept input id answered %v", err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM admissions WHERE admission_id = 'input'`); n != 1 {
		t.Fatalf("the refused delete left %d live inputs", n)
	}
}

// The delete body of the runtime authority walks the session, refuses session_pinned over a pinned session of its walk when it keeps
// pins, and otherwise removes the walk: the chat of each removed session moves to its next conversation generation, and a branch of a
// removed session loses its parent and moves to its next revision (upstream delete_in_transaction; test_delete_keep_pinned)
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
	refusedWith(t, err, fault.ReasonSessionPinned, "a delete that keeps pins")
	stillThere(t, st, "the pinned delete", "root", "root-sub", "root-branch")
	var removed []string
	retiringIn(t, st, func(tx *sql.Tx) error {
		var err error
		removed, err = st.deleteInTransaction(ctx, tx, "root", "", false, nil)
		return err
	})
	if !slices.Equal(removed, []string{"root", "root-sub"}) {
		t.Fatalf("the delete removed %v", removed)
	}
	goneForGood(t, st, "the delete", "root", "root-sub")
	if n := readCount(t, st, `SELECT generation FROM conversation_generations WHERE source = 'tui' AND session_key = 'chat-1'`); n != 1 {
		t.Fatalf("the conversation generation of the chat is %d, want 1", n)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE id = 'root-branch' AND parent_session_id IS NULL AND runtime_revision = ?`,
		revision+1); n != 1 {
		t.Fatalf("the branch kept its parent or its revision")
	}
}

// A profile delete refuses while a session of the profile has live work and removes nothing. Once the work settled every session of
// the profile goes with its ids retired for good and its inputs kept, and the sessions of other profiles stay (defect 7.8)
func TestClearRefusesLiveWorkAndRetiresTheProfile(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	work := besideSession(t, st, "work", "")
	stays := authoritySession(t, st)
	ledgerInsert(t, st, "work-input", work, "[]", "queued", "", nil, nil)
	refusedWith(t, st.Clear(ctx, "work"), fault.ReasonSessionBusy, "a profile delete over a queued input")
	stillThere(t, st, "the refused profile delete", work)
	fencedExec(t, st, `UPDATE admissions SET status = 'terminal', outcome = 'cancelled', settled_at = 1 WHERE admission_id = 'work-input'`)
	if err := st.Clear(ctx, "work"); err != nil {
		t.Fatal(err)
	}
	goneForGood(t, st, "the profile delete", work)
	stillThere(t, st, "another profile", stays)
	if n := readCount(t, st, `SELECT COUNT(*) FROM retired_admissions WHERE admission_id = 'work-input'`); n != 1 {
		t.Fatalf("the profile delete kept %d inputs", n)
	}
}

// A delete records the media that the inputs of a removed session named as retirement candidates, keyed by the digest of the path, the
// first record of a path winning: attachments, native text media, the documents a hosted prompt names under the media root and the media
// of an API turn. An item that is not an object or has no path is left out and stops nothing (upstream retire_media)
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
			t.Fatalf("the candidate of %s reads %s, %v", path, jsonx.Text(value), err)
		}
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM retired_media`); n != 3 {
		t.Fatalf("the delete recorded %d candidates, want 3", n)
	}
}

// A sweep over a settled hosted input whose prompt names a document with a lone surrogate in its path still removes every session it
// sweeps and leaves no input in the ledger, and the document is recorded as a media candidate whose path reads back byte for byte under
// the digest of the path (upstream test_runtime_admission.py test_a_stored_surrogate_document_path_does_not_abort_the_prune_sweep)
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
		t.Fatalf("the sweep removed %v, want %s and %s", swept, first, second)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM admissions`); n != 0 {
		t.Fatalf("the sweep left %d inputs in the ledger", n)
	}
	candidates, err := ledger{st}.RetiredCandidates(ctx, authority.CandidateMedia)
	if err != nil || len(candidates) != 1 {
		t.Fatalf("RetiredCandidates() = %v, %v, want the one document", candidates, err)
	}
	sum := sha256.Sum256([]byte(path))
	object, ok := candidates[0].Value.(*jsonx.Object)
	if !ok || candidates[0].Key != hex.EncodeToString(sum[:]) || object.Value("path") != path {
		t.Fatalf("the candidate is %s %s, want the path %q under its digest", candidates[0].Key, jsonx.Text(candidates[0].Value), path)
	}
}

// A delete records the hosted documents that the inputs of the removed session name only under the media root it is given, so a document
// under another root stays out until a delete under that root records it (upstream test_admission_media_contract.py
// test_a_delete_retires_the_hosted_documents_under_the_given_media_root and the media roots of
// test_a_runtime_delete_retires_the_hosted_documents_under_its_media_root)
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
				t.Fatalf("the candidate %s reads %s, want a path and its digest", candidate.Key, jsonx.Text(candidate.Value))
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
			t.Fatalf("after the delete of %s under %s the candidates are %q, want %q", step.session, step.root, got, want)
		}
	}
}

// Every way a session leaves the store publishes the whole deletion fence in the write that removes it: the session is gone with its id
// retired, the routes that named it go, the exact retry of its settled input answers that input from its tombstone, and a late usage
// write for it is refused instead of making the row again. The user's deletes, the delete of an empty session, the profile delete, the
// runtime delete, the prune sweep, the clean-up of a listing, the sweep of empty sessions and the never active prune all do (upstream
// test_legacy_delete_publishes_the_full_retirement_fence, test_legacy_delete_retires_terminal_ledger_rows_and_refuses_live_work,
// test_late_accounting_backfill_cannot_resurrect_a_retired_session)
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
		{name: "the runtime delete", remove: func(t *testing.T, st *store, epoch authority.Epoch, id string) []string {
			out := mutNow(t, st, epoch, id, "req-delete", authority.Delete{})
			if out.Gone == nil {
				t.Fatalf("the runtime delete answered %+v, want the delete event", out)
			}
			return out.Gone.Sessions
		}},
		{name: "the prune sweep", prepare: unowned, remove: func(t *testing.T, st *store, _ authority.Epoch, id string) []string {
			out, err := st.Prune(t.Context(), pruneAll())
			if err != nil {
				t.Fatal(err)
			}
			return answeredIDs(out)
		}},
		{name: "the clean-up of a listing", prepare: unowned, remove: func(t *testing.T, st *store, _ authority.Epoch, id string) []string {
			out, err := st.Prune(t.Context(), &sessionsv1.PruneRequest{Filter: &sessionsv1.Filter{Ids: []string{id}}})
			if err != nil {
				t.Fatal(err)
			}
			return answeredIDs(out)
		}},
		{name: "the sweep of empty sessions", prepare: func(t *testing.T, st *store, id string) {
			fencedExec(t, st, `UPDATE sessions SET surface = ?, started_at = ?, ended_at = ? WHERE id = ?`, ghostSurface, now()-3*86400,
				now()-2*86400, id)
		}, remove: func(t *testing.T, st *store, _ authority.Epoch, id string) []string {
			found, err := st.sweepEmpty(t.Context(), "", false)
			if err != nil {
				t.Fatal(err)
			}
			return found.Ghosts
		}},
		{name: "the never active prune", prepare: func(t *testing.T, st *store, id string) {
			fencedExec(t, st, `UPDATE sessions SET session_key = 'agent:main:chatapp:dm:fence', started_at = ?, last_activity_at = NULL
				WHERE id = ?`, now()-45*orphanDay, id)
		}, remove: func(t *testing.T, st *store, _ authority.Epoch, id string) []string {
			pruned, err := routing{st}.PruneNeverActive(t.Context(), "", orphanAge)
			if err != nil {
				t.Fatal(err)
			}
			return pruned.Removed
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
				t.Fatalf("the delete removed %v, want %s", removed, id)
			}
			if _, err := st.Get(ctx, id); !errors.Is(err, sessions.ErrNotFound) {
				t.Fatalf("the session still reads back: %v", err)
			}
			retiredAs(t, st, id, true)
			if routes, err := st.Routes(ctx, "fence"); err != nil || len(routes) != 0 {
				t.Fatalf("the routes left are %v, %v", routes, err)
			}
			again, created, err := l.Admit(ctx, admInput(epoch, id, "once", "ask once"))
			if err != nil || created || again.ID != admission || again.Status != authority.AdmissionTerminal || again.Retired.IsZero() {
				t.Fatalf("the exact retry answered %+v, %v, %v, want the tombstone of %s", again, created, err, admission)
			}
			var retired *fault.Retired
			if err := st.AuxiliaryUsage(ctx, id, "vision", auxCall(routeA, 1, 0, 1, 0)); !errors.As(err, &retired) {
				t.Fatalf("a late usage write answered %v, want the retired refusal", err)
			}
			if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE id = ?`, id); n != 0 {
				t.Fatalf("the late usage write made the row of the deleted session again")
			}
		})
	}
}

// Past the retry horizon the reaper takes the kept inputs of deleted sessions and the marker of a user's delete stays: the exact retry of
// an input whose tombstone aged out is refused as not_found, a create and a late usage write of the id are refused as retired, and an
// input whose delete is younger than the horizon still answers from its tombstone. A deleted compressed root goes with its continuation,
// both ids stay fenced after the reap, and the branch made from the continuation stays without a parent (upstream
// test_tombstones_past_the_retry_horizon_are_reclaimed_by_the_prune_pass, test_a_deleted_session_is_never_recreated_after_the_horizon,
// test_a_deleted_compressed_root_leaves_its_branch_and_no_reusable_id)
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
	// The deletes of the first session and of the compressed root were eight days ago
	fencedExec(t, st, `UPDATE retired_admissions SET retired_at = ? WHERE session_id IN (?, 'root')`, beyondHorizon(), old)
	fencedExec(t, st, `UPDATE retired_sessions SET retired_at = ? WHERE session_id IN (?, 'root', 'tip')`, beyondHorizon(), old)
	retiringIn(t, st, func(tx *sql.Tx) error { return pruneTombstones(ctx, tx) })
	if got := fencedText(t, st, `SELECT group_concat(admission_id, ' ') FROM retired_admissions`); got != youngInput {
		t.Fatalf("the reap left the tombstones %s, want %s alone", got, youngInput)
	}
	_, _, err := l.Admit(ctx, admInput(epoch, old, "r", "ask r"))
	refusedWith(t, err, fault.ReasonNotFound, "the exact retry of "+oldInput+" past the horizon")
	again, created, err := l.Admit(ctx, admInput(epoch, young, "r", "ask r"))
	if err != nil || created || again.ID != youngInput || again.Retired.IsZero() {
		t.Fatalf("the exact retry within the horizon answered %+v, %v, %v", again, created, err)
	}
	found, err := l.SettledResult(ctx, youngInput, nil)
	if err != nil || found == nil {
		t.Fatalf("SettledResult() = %+v, %v", found, err)
	}
	if inner, _ := found.Result.Value("result").(*jsonx.Object); inner.Value("final_response") != "reply to r" {
		t.Fatalf("the kept result is %s, want the reply", jsonx.Text(found.Result))
	}
	for _, id := range []string{old, "root", "tip"} {
		retiredAs(t, st, id, true)
		var retired *fault.Retired
		if _, err := st.CreateExclusive(ctx, &sessionsv1.Session{Id: id, Profile: "default", Source: "cli"}, ""); !errors.As(err, &retired) {
			t.Fatalf("a create of the deleted id %s answered %v", id, err)
		}
		if err := st.AuxiliaryUsage(ctx, id, "vision", auxCall(routeA, 1, 0, 1, 0)); !errors.As(err, &retired) {
			t.Fatalf("a late usage write for %s answered %v", id, err)
		}
	}
	if _, err := st.Get(ctx, "branch"); err != nil {
		t.Fatalf("the branch is gone: %v", err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE id = 'branch' AND parent_session_id IS NULL AND relation = ?`,
		sessions.RelationBranch); n != 1 {
		t.Fatalf("the branch kept its parent or lost its relation")
	}
}

// A delete reads only the routes and the local receipts that name its own sessions, so a route of another chat whose entry is a list or
// names its session as a number, and a local receipt of another session whose entry is a list or whose lineage is no list or no JSON,
// never stop the user's delete, the runtime delete or the prune sweep of a session, and each is left as it was (upstream
// test_a_malformed_unrelated_route_or_policy_row_cannot_abort_a_delete)
func TestUnrelatedMalformedRowsNeverStopADelete(t *testing.T) {
	t.Parallel()
	for _, remove := range []string{"Delete", "the runtime delete", "the prune sweep"} {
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
			// A pin keeps the other sessions out of the prune, so only their rows are in the way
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
			case "the runtime delete":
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
				t.Fatalf("the delete removed %v, want %s", removed, target)
			}
			retiredAs(t, st, target, true)
			stillThere(t, st, "the sessions of the malformed rows", "other-a", "other-b")
			if after := fencedText(t, st, unrelated); after != before {
				t.Fatalf("the unrelated rows read %s after the delete, want %s", after, before)
			}
		})
	}
}

// The check for live work that a sweep runs on every session it may remove, and the idle guards of every delete and of every write that
// publishes a target, seek only the live rows of the session in the session and status index of the ledger and of the worker
// executions, so a session with a long settled history is answered without reading that history (upstream _LIVE_LEDGER_SQL;
// test_pending_and_idle_probes_do_not_scan_finished_history, its prune_live_check and require_idle probes)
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
				t.Errorf("the probe with queued %v reads %s, want a seek on the session and the status in %s", queued, strings.Join(steps, "; "),
					table)
			}
		}
	}
}

// A delete is one write: when a later step of the runtime delete fails, here the store of its change receipt, the session stays with its
// input and its execution, and no marker or tombstone is left. The delete sent again goes through and leaves no row that names a missing
// row and no input, execution or receipt of the session, and every later request answers from what the delete kept: the delete sent again
// answers its receipt, the input sent again answers from its tombstone with an empty payload, the request id with another payload, sender
// or request id is refused, and a write of the execution is refused without bringing a row back (upstream
// test_used_history_retirement_is_atomic_and_exact)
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
		t.Fatalf("the delete whose receipt failed answered %v", err)
	}
	stillThere(t, st, "the delete whose receipt failed", id)
	if got := admStatus(t, st, input); got != "terminal:completed" {
		t.Fatalf("the input of the session reads %s after the failed delete", got)
	}
	if n := readCount(t, st, `SELECT (SELECT COUNT(*) FROM retired_admissions) + (SELECT COUNT(*) FROM retired_workers) +
		(SELECT COUNT(*) FROM worker_receipts WHERE execution_id = 'worker')`); n != 1 {
		t.Fatalf("the failed delete left the tombstones or the receipts at %d rows, want the one receipt", n)
	}
	fencedExec(t, st, `DROP TRIGGER retire_receipt_refused`)
	out, err := mutSend(t, st, epoch, id, "req-delete", revision, generation, authority.Delete{})
	if err != nil {
		t.Fatal(err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM pragma_foreign_key_check`); n != 0 {
		t.Fatalf("the delete left %d rows that name a missing row", n)
	}
	if n := readCount(t, st, `SELECT (SELECT COUNT(*) FROM admissions) + (SELECT COUNT(*) FROM worker_executions) +
		(SELECT COUNT(*) FROM worker_receipts)`); n != 0 {
		t.Fatalf("the delete left %d inputs, executions or receipts", n)
	}
	replay, err := mutSend(t, st, epoch, id, "req-delete", revision, generation, authority.Delete{})
	if err != nil || !replay.Replayed || !jsonx.Equal(replay.Result, out.Result) {
		t.Fatalf("the delete sent again answered %+v, %v, want the receipt %v", replay, err, out.Result)
	}
	again, created, err := l.Admit(ctx, admInput(epoch, id, "once", "ask once"))
	if err != nil || created || again.ID != input || again.Status != authority.AdmissionTerminal || len(again.Payload.Keys()) != 0 {
		t.Fatalf("the input sent again answered %+v, %v, %v, want its tombstone without the payload", again, created, err)
	}
	for what, c := range map[string]struct {
		in     authority.Input
		reason string
	}{
		"another payload": {admInput(epoch, id, "once", "changed"), fault.ReasonAdmissionConflict},
		"another sender": {authority.Input{Epoch: epoch, Principal: "local:foreign", Session: id, Request: "once",
			Payload: map[string]any{"text": "ask once"}}, fault.ReasonNotFound},
		"another request id": {admInput(epoch, id, "fresh", "ask once"), fault.ReasonNotFound},
	} {
		_, _, err := l.Admit(ctx, c.in)
		refusedWith(t, err, c.reason, "an input under "+what)
	}
	at := workers.Ident{Epoch: epoch, Execution: "worker", Session: id, Generation: 1, Sequence: 2}
	if _, err := (executions{st}).Persist(ctx, at, workers.OpFinish, json.RawMessage(`{}`)); err == nil {
		t.Fatal("a write of the execution of the deleted session went through")
	}
	if n := readCount(t, st, `SELECT (SELECT COUNT(*) FROM worker_executions) + (SELECT COUNT(*) FROM worker_receipts) +
		(SELECT COUNT(*) FROM sessions WHERE id = ?)`, id); n != 0 {
		t.Fatalf("the late write of the execution brought %d rows back", n)
	}
}
