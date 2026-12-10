package sessions

import (
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
)

// endsSession inserts a session on the tui surface with the session key and the chat id, each NULL when it is empty
func endsSession(t *testing.T, st *store, id, key, chat string) {
	t.Helper()
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, session_key, chat_id, started_at)
		VALUES (?, 'default', 'tui', 'tui', NULLIF(?, ''), NULLIF(?, ''), 1)`, id, key, chat)
}

// endsWorker inserts a worker execution of the session with the status
func endsWorker(t *testing.T, st *store, id, session, status string) {
	t.Helper()
	fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
		VALUES (?, ?, 'compute', 1, 1, ?, 'digest')`, id, session, status)
}

// endsReceipt inserts the local receipt of the creation id, routed to the target, with the stored lineage text, NULL when it is empty
func endsReceipt(t *testing.T, st *store, owner, target, lineage string) {
	t.Helper()
	fencedExec(t, st, `INSERT INTO session_receipts (session_id, profile, principal_id, request_id, route, target_id, entry_json, policy_json,
		lineage_json, created_at) VALUES (?, 'default', 'uid:7', 'req', 'route:' || ?, ?, '{}', '{}', NULLIF(?, ''), 1)`, owner, owner, target, lineage)
}

// endsOneWrite runs the call and fails the test unless the call committed exactly one write of the store
func endsOneWrite(t *testing.T, st *store, what string, call func()) {
	t.Helper()
	before := st.writes.Load()
	call()
	if n := st.writes.Load() - before; n != 1 {
		t.Fatalf("%s committed %d writes, want 1", what, n)
	}
}

// A viewer close is stored over the one before it and forgotten only while it is still exactly the record, each in one write under the
// epoch fence of this process: an earlier epoch of this process, the epoch of another process and an epoch nobody began are refused as
// stale_epoch and change nothing. The reads answer the stored record and every close ordered by session (upstream
// test_viewer_close_writes_are_one_write, test_a_stale_owner_cannot_delete_a_stored_close)
func TestViewerClosesAreStoredAndForgottenUnderTheFence(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	st, _ := openTestStore(t, dir)
	other, _ := openTestStore(t, dir)
	earlier := begunEpoch(t, st, "owner")
	epoch := begunEpoch(t, st, "owner again")
	theirs := begunEpoch(t, other, "other")
	first, second := `{"op":"a","reason":"cli_close"}`, `{"op":"b","reason":"tui_close"}`
	endsOneWrite(t, st, "storing a close", func() {
		if err := st.StoreViewerClose(ctx, epoch, "chat", first); err != nil {
			t.Fatal(err)
		}
	})
	if err := st.StoreViewerClose(ctx, epoch, "chat", second); err != nil {
		t.Fatal(err)
	}
	if err := st.StoreViewerClose(ctx, epoch, "alpha", first); err != nil {
		t.Fatal(err)
	}
	for _, stale := range []authority.Epoch{earlier, theirs, epoch + 100} {
		staleEpoch(t, st.StoreViewerClose(ctx, stale, "chat", first), "storing a close under epoch "+stale.String())
		forgot, err := st.ForgetViewerClose(ctx, stale, "chat", second)
		staleEpoch(t, err, "forgetting a close under epoch "+stale.String())
		if forgot {
			t.Fatalf("a close was forgotten under epoch %s", stale)
		}
	}
	if record, found, err := st.ViewerClose(ctx, "chat"); err != nil || !found || record != second {
		t.Fatalf("the stored close reads %q, %v, %v, want the newer record", record, found, err)
	}
	want := []authority.StoredClose{{Session: "alpha", Record: first}, {Session: "chat", Record: second}}
	if closes, err := st.ViewerCloses(ctx); err != nil || !slices.Equal(closes, want) {
		t.Fatalf("the stored closes are %v, %v, want %v", closes, err, want)
	}
	if forgot, err := st.ForgetViewerClose(ctx, epoch, "chat", first); err != nil || forgot {
		t.Fatalf("forgetting a close that a newer one replaced answered %v, %v", forgot, err)
	}
	endsOneWrite(t, st, "forgetting a close", func() {
		if forgot, err := st.ForgetViewerClose(ctx, epoch, "chat", second); err != nil || !forgot {
			t.Fatalf("forgetting the stored close answered %v, %v", forgot, err)
		}
	})
	if record, found, err := st.ViewerClose(ctx, "chat"); err != nil || found || record != "" {
		t.Fatalf("the forgotten close reads %q, %v, %v", record, found, err)
	}
	if forgot, err := st.ForgetViewerClose(ctx, epoch, "chat", second); err != nil || forgot {
		t.Fatalf("forgetting a close twice answered %v, %v", forgot, err)
	}
	if closes, err := st.ViewerCloses(ctx); err != nil || !slices.Equal(closes, want[:1]) {
		t.Fatalf("the stored closes are %v, %v, want %v", closes, err, want[:1])
	}
}

// The boot sweep of viewer closes forgets, in one write under the epoch fence, exactly the closes with nothing left to finish: the
// session holds a local receipt whose target ended other than by a summary, the session has no queued, started or unknown input, and
// neither the session nor the target has a live worker. A close without a receipt stays, settled work holds nothing back, and a stale
// epoch forgets nothing (upstream forget_finished_closes, _FINISHED_CLOSES_SQL)
func TestForgetFinishedViewerClosesDropsOnlyFinishedOnes(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	epoch := begunEpoch(t, st, "owner")
	bound := []string{"done", "settled", "summarized", "open", "queued", "busy-here", "busy-there"}
	for _, id := range bound {
		endsSession(t, st, id, "", "")
		endsSession(t, st, id+"-tip", "", id)
		endsReceipt(t, st, id, id+"-tip", "")
	}
	endsSession(t, st, "unbound", "", "")
	fencedExec(t, st, `UPDATE sessions SET ended_at = 5, end_reason = ? WHERE id IN ('done-tip', 'settled-tip', 'queued-tip', 'busy-here-tip',
		'busy-there-tip', 'unbound')`, sessions.EndReset)
	fencedExec(t, st, `UPDATE sessions SET ended_at = 5, end_reason = ? WHERE id = 'summarized-tip'`, sessions.EndCompression)
	ledgerInsert(t, st, "settled-input", "settled", "[]", "terminal", "completed", 1, 1)
	ledgerInsert(t, st, "queued-input", "queued", "[]", "queued", "", 1, nil)
	endsWorker(t, st, "done-run", "done", "terminal")
	endsWorker(t, st, "busy-here-run", "busy-here", "running")
	endsWorker(t, st, "busy-there-run", "busy-there-tip", "unknown")
	for _, id := range append(bound, "unbound") {
		if err := st.StoreViewerClose(ctx, epoch, id, "close-"+id); err != nil {
			t.Fatal(err)
		}
	}
	_, err := st.ForgetFinishedViewerCloses(ctx, epoch+1)
	staleEpoch(t, err, "the sweep under an epoch nobody began")
	var forgot int
	endsOneWrite(t, st, "the sweep of finished closes", func() {
		if forgot, err = st.ForgetFinishedViewerCloses(ctx, epoch); err != nil {
			t.Fatal(err)
		}
	})
	if forgot != 2 {
		t.Fatalf("the sweep forgot %d closes, want 2", forgot)
	}
	closes, err := st.ViewerCloses(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, stored := range closes {
		kept = append(kept, stored.Session)
	}
	if want := []string{"busy-here", "busy-there", "open", "queued", "summarized", "unbound"}; !slices.Equal(kept, want) {
		t.Fatalf("the sweep kept the closes of %v, want %v", kept, want)
	}
	if forgot, err := st.ForgetFinishedViewerCloses(ctx, epoch); err != nil || forgot != 0 {
		t.Fatalf("a second sweep forgot %d, %v", forgot, err)
	}
}

// The ledger status of a key is the status of an unsettled input sent to it, else the status of an unsettled worker on it, and empty
// when the key has neither or names no session (upstream pending_ledger_status, _CANONICAL_PENDING_SQL)
func TestPendingLedgerStatusReadsUnsettledWork(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	for _, id := range []string{"quiet", "settled", "queued", "both", "worker"} {
		endsSession(t, st, id, "", "")
	}
	ledgerInsert(t, st, "settled-input", "settled", "[]", "terminal", "completed", 1, 1)
	endsWorker(t, st, "settled-run", "settled", "terminal")
	ledgerInsert(t, st, "queued-input", "queued", "[]", "queued", "", 1, nil)
	ledgerInsert(t, st, "both-input", "both", "[]", "started", "", 1, 1)
	endsWorker(t, st, "both-run", "both", "running")
	endsWorker(t, st, "worker-run", "worker", "unknown")
	for key, want := range map[string]string{"quiet": "", "settled": "", "queued": "queued", "both": "started", "worker": "unknown",
		"missing": ""} {
		if got, err := st.PendingLedgerStatus(ctx, key); err != nil || got != want {
			t.Errorf("PendingLedgerStatus(%s) = %q, %v, want %q", key, got, err, want)
		}
	}
}

// The pending probe seeks the live rows of the session in the session and status index of each table, so a session with a long settled
// history is answered without reading that history (upstream test_pending_and_idle_probes_do_not_scan_finished_history)
func TestPendingProbeReadsOnlyLiveRows(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	rows, err := readDB(t, st).QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+pendingProbe, "s")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seeks := map[string]bool{}
	var steps []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		steps = append(steps, detail)
		for _, table := range []string{"admissions", "worker_executions"} {
			if strings.Contains(detail, "SEARCH "+table+" ") && strings.Contains(detail, "(session_id=? AND status=?)") {
				seeks[table] = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !seeks["admissions"] || !seeks["worker_executions"] {
		t.Fatalf("the pending probe reads %s, want a seek on the session and the status in both tables", strings.Join(steps, "; "))
	}
}

// A viewer's end waits for the ledger: unsettled work on the session, on the key, on the local chat id the session carries or on the
// creation id whose receipt lineage lists the session keeps the session open, and the end is one write either way. Once the work settled
// the session ends with the reason; a session that ended keeps its first end and a missing one answers true. A chat id without the local
// prefix and a receipt that does not list the session are not its conversation, and neither is a receipt whose stored lineage is no list.
// An end for a reset reason moves the generation of the chat's conversation once, and no other end does (upstream
// test_end_unless_ledger_busy_refuses_while_work_is_pending, test_end_unless_ledger_busy_is_one_write, _end_unless_ledger_busy,
// local_lineage_owner, _end_and_bump)
func TestEndUnlessLedgerBusyWaitsForTheLedger(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	ended := func(id string) string {
		t.Helper()
		return fencedText(t, st, `SELECT COALESCE(end_reason, '') || ':' || (ended_at IS NOT NULL) FROM sessions WHERE id = ?`, id)
	}
	end := func(id, key, reason string) bool {
		t.Helper()
		free, err := st.EndUnlessLedgerBusy(ctx, id, key, reason)
		if err != nil {
			t.Fatalf("EndUnlessLedgerBusy(%s, %q, %s): %v", id, key, reason, err)
		}
		return free
	}
	endsSession(t, st, "view", "", "")
	ledgerInsert(t, st, "view-input", "view", "[]", "queued", "", 1, nil)
	var free bool
	endsOneWrite(t, st, "an end the ledger holds back", func() { free = end("view", "", "tui_close") })
	if free || ended("view") != ":0" {
		t.Fatalf("an end over a queued input answered %v and left %q", free, ended("view"))
	}
	fencedExec(t, st, `UPDATE admissions SET status = 'terminal', outcome = 'cancelled', settled_at = 2 WHERE admission_id = 'view-input'`)
	endsOneWrite(t, st, "an end the ledger allows", func() { free = end("view", "", "tui_close") })
	if !free || ended("view") != "tui_close:1" {
		t.Fatalf("an end after the input settled answered %v and left %q", free, ended("view"))
	}
	stamp := fencedText(t, st, `SELECT ended_at FROM sessions WHERE id = 'view'`)
	if !end("view", "", "other") || ended("view") != "tui_close:1" || fencedText(t, st, `SELECT ended_at FROM sessions WHERE id = 'view'`) != stamp {
		t.Fatalf("a second end left %q", ended("view"))
	}
	if !end("missing", "", "tui_close") {
		t.Fatal("the end of a missing session answered false")
	}

	endsSession(t, st, "keyed", "", "")
	endsSession(t, st, "by-key", "", "")
	ledgerInsert(t, st, "keyed-input", "keyed", "[]", "started", "", 1, 1)
	endsSession(t, st, "local-chat", "", "")
	endsSession(t, st, "by-chat", "", "local-chat")
	endsWorker(t, st, "chat-run", "local-chat", "running")
	endsSession(t, st, "adopted", "", "")
	endsSession(t, st, "segment", "", "adopted")
	endsReceipt(t, st, "adopted", "segment", `["adopted","segment"]`)
	ledgerInsert(t, st, "adopted-input", "adopted", "[]", "queued", "", 1, nil)
	endsSession(t, st, "stray", "", "adopted")
	endsSession(t, st, "plain-chat", "", "")
	endsSession(t, st, "by-plain", "", "plain-chat")
	ledgerInsert(t, st, "plain-input", "plain-chat", "[]", "queued", "", 1, nil)
	endsSession(t, st, "running", "", "")
	endsWorker(t, st, "running-run", "running", "registered")
	endsSession(t, st, "broken", "", "")
	endsReceipt(t, st, "broken", "broken", `{"lineage":"no list"}`)
	ledgerInsert(t, st, "broken-input", "broken", "[]", "queued", "", 1, nil)
	endsSession(t, st, "beside-broken", "", "broken")
	for _, held := range [][2]string{{"by-key", "keyed"}, {"by-chat", ""}, {"segment", ""}, {"running", ""}} {
		if end(held[0], held[1], "tui_close") || ended(held[0]) != ":0" {
			t.Errorf("the end of %s with key %q went through the work its conversation holds", held[0], held[1])
		}
	}
	for _, id := range []string{"stray", "by-plain", "beside-broken"} {
		if !end(id, "", "tui_close") || ended(id) != "tui_close:1" {
			t.Errorf("the end of %s waited for work of another conversation: %q", id, ended(id))
		}
	}

	generation := func() string {
		t.Helper()
		return fencedText(t, st, `SELECT COALESCE((SELECT generation FROM conversation_generations WHERE source = 'telegram'
			AND session_key = 'chat-key'), 0)`)
	}
	for _, step := range []struct {
		id, reason, want string
	}{
		{"reset", sessions.EndReset, "1"},
		{"reset", sessions.EndReset, "1"},
		{"idle", sessions.EndIdle, "2"},
		{"closed", "tui_close", "2"},
		{"new", sessions.EndNewSession, "2"},
		{"summarized", sessions.EndCompression, "2"},
	} {
		if fencedText(t, st, `SELECT COUNT(*) FROM sessions WHERE id = ?`, step.id) == "0" {
			endsSession(t, st, step.id, "chat-key", "")
			fencedExec(t, st, `UPDATE sessions SET surface = 'telegram' WHERE id = ?`, step.id)
		}
		if !end(step.id, "", step.reason) || generation() != step.want {
			t.Fatalf("after the end of %s for %s the conversation generation is %s, want %s", step.id, step.reason, generation(), step.want)
		}
	}
	endsSession(t, st, "keyless", "", "")
	if !end("keyless", "", sessions.EndReset) || fencedText(t, st, `SELECT COUNT(*) FROM conversation_generations`) != "1" {
		t.Fatal("the reset of a session without a chat moved a conversation generation")
	}

	endsSession(t, st, "torn", "chat-key", "")
	fencedExec(t, st, `UPDATE sessions SET surface = 'telegram' WHERE id = 'torn'`)
	endsBumpRefused(t, st, true)
	if _, err := st.EndUnlessLedgerBusy(ctx, "torn", "", sessions.EndReset); err == nil {
		t.Fatal("an end whose conversation generation the store refused succeeded")
	}
	if ended("torn") != ":0" || generation() != "2" {
		t.Fatalf("a failed end left %q with the conversation generation %s", ended("torn"), generation())
	}
	endsBumpRefused(t, st, false)
	if !end("torn", "", sessions.EndReset) || ended("torn") != sessions.EndReset+":1" || generation() != "3" {
		t.Fatalf("the end after the failed one left %q with the conversation generation %s", ended("torn"), generation())
	}
}

// endsBumpRefused makes the store refuse every write of a conversation generation while refused is set, and takes the refusal away
// otherwise, so an end that moves a generation fails after its first statement
func endsBumpRefused(t *testing.T, st *store, refused bool) {
	t.Helper()
	for _, event := range []string{"INSERT", "UPDATE"} {
		name := "ends_bump_refused_" + event
		if !refused {
			fencedExec(t, st, `DROP TRIGGER `+name)
			continue
		}
		fencedExec(t, st, `CREATE TRIGGER `+name+` BEFORE `+event+` ON conversation_generations
			BEGIN SELECT RAISE(ABORT, 'the conversation generation was refused for the test'); END`)
	}
}

// The end after a settlement ends the session only when the epoch is live and held by this process, the session's turn generation is
// the settled one, the admission settled on the session at that generation and under its own epoch, nothing on the session is pending
// and the session is open; every miss is false and no refusal, also a retired epoch and the epoch of another process. A settlement under
// an earlier epoch ends under the newer one, the end is one write, and a reset reason moves the conversation generation (upstream
// test_end_after_settlement_ends_only_a_settled_quiet_session, test_end_after_settlement_answers_false_on_a_stale_epoch,
// test_end_after_settlement_is_one_write, finalize_webhook)
func TestEndAfterSettlementEndsOnlyASettledQuietSession(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	st, _ := openTestStore(t, dir)
	other, _ := openTestStore(t, dir)
	epoch := begunEpoch(t, st, "owner")
	theirs := begunEpoch(t, other, "other")
	settledTurn := func(session string) authority.Fence {
		t.Helper()
		endsSession(t, st, session, session+"-key", "")
		fencedExec(t, st, `UPDATE sessions SET runtime_generation = 3 WHERE id = ?`, session)
		ledgerInsert(t, st, session+"-turn", session, "[]", "terminal", "completed", int64(epoch), 3)
		return authority.Fence{Epoch: epoch, Generation: 3}
	}
	settle := func(e authority.Epoch, session, admission string, fence authority.Fence, reason string) bool {
		t.Helper()
		ended, err := st.EndAfterSettlement(ctx, e, session, admission, fence, reason)
		if err != nil {
			t.Fatalf("EndAfterSettlement(%s, %s, %s, %+v): %v", e, session, admission, fence, err)
		}
		return ended
	}
	fence := settledTurn("hook")
	ledgerInsert(t, st, "other-turn", "hook", "[]", "terminal", "completed", int64(epoch), 2)
	for _, miss := range []struct {
		what, session, admission string
		fence                    authority.Fence
		epoch                    authority.Epoch
	}{
		{"a missing session", "none", "hook-turn", fence, epoch},
		{"another admission", "hook", "other-turn", fence, epoch},
		{"another admission epoch", "hook", "hook-turn", authority.Fence{Epoch: epoch + 5, Generation: 3}, epoch},
		{"another generation", "hook", "hook-turn", authority.Fence{Epoch: epoch, Generation: 4}, epoch},
		{"the epoch of another process", "hook", "hook-turn", fence, theirs},
		{"an epoch nobody began", "hook", "hook-turn", fence, theirs + 10},
	} {
		if settle(miss.epoch, miss.session, miss.admission, miss.fence, "webhook_complete") {
			t.Fatalf("%s ended the session", miss.what)
		}
	}
	ledgerInsert(t, st, "hook-next", "hook", "[]", "queued", "", 1, nil)
	if settle(epoch, "hook", "hook-turn", fence, "webhook_complete") {
		t.Fatal("a pending input let the session end")
	}
	fencedExec(t, st, `UPDATE admissions SET status = 'terminal', outcome = 'cancelled', settled_at = 2 WHERE admission_id = 'hook-next'`)
	endsWorker(t, st, "hook-run", "hook", "running")
	if settle(epoch, "hook", "hook-turn", fence, "webhook_complete") {
		t.Fatal("a running worker let the session end")
	}
	fencedExec(t, st, `UPDATE worker_executions SET status = 'terminal' WHERE execution_id = 'hook-run'`)
	if fencedText(t, st, `SELECT ended_at IS NULL FROM sessions WHERE id = 'hook'`) != "1" {
		t.Fatal("a miss wrote the end")
	}
	var ended bool
	endsOneWrite(t, st, "the end after a settlement", func() { ended = settle(epoch, "hook", "hook-turn", fence, "webhook_complete") })
	if !ended || fencedText(t, st, `SELECT end_reason FROM sessions WHERE id = 'hook'`) != "webhook_complete" {
		t.Fatal("the settled quiet session did not end")
	}
	if settle(epoch, "hook", "hook-turn", fence, "webhook_complete") {
		t.Fatal("an ended session ended again")
	}

	earlier := settledTurn("fenced")
	newer := begunEpoch(t, st, "owner again")
	if settle(epoch, "fenced", "fenced-turn", earlier, sessions.EndReset) {
		t.Fatal("a retired epoch ended the session")
	}
	endsBumpRefused(t, st, true)
	if _, err := st.EndAfterSettlement(ctx, newer, "fenced", "fenced-turn", earlier, sessions.EndReset); err == nil {
		t.Fatal("an end whose conversation generation the store refused succeeded")
	}
	if fencedText(t, st, `SELECT ended_at IS NULL FROM sessions WHERE id = 'fenced'`) != "1" {
		t.Fatal("a failed end after a settlement left the end written")
	}
	endsBumpRefused(t, st, false)
	if !settle(newer, "fenced", "fenced-turn", earlier, sessions.EndReset) {
		t.Fatal("a settlement under the earlier epoch did not end under the newer one")
	}
	if got := fencedText(t, st, `SELECT generation FROM conversation_generations WHERE source = 'tui' AND session_key = 'fenced-key'`); got != "1" {
		t.Fatalf("the reset after a settlement left the conversation generation %q", got)
	}
	if got := fencedText(t, st, `SELECT COUNT(*) FROM conversation_generations WHERE session_key = 'hook-key'`); got != "0" {
		t.Fatalf("an end for a reason that is no reset moved the conversation generation: %s rows", got)
	}
}
