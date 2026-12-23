package sessions

import (
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
)

// endsSession inserts a session with optional session key and chat ID.
func endsSession(t *testing.T, st *store, id, key, chat string) {
	t.Helper()
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, session_key, chat_id, started_at)
		VALUES (?, 'default', 'tui', 'tui', NULLIF(?, ''), NULLIF(?, ''), 1)`, id, key, chat)
}

// endsWorker inserts a worker execution for session with status.
func endsWorker(t *testing.T, st *store, id, session, status string) {
	t.Helper()
	fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
		VALUES (?, ?, 'compute', 1, 1, ?, 'digest')`, id, session, status)
}

// endsReceipt inserts a local receipt routing creation to target with optional lineage JSON.
func endsReceipt(t *testing.T, st *store, owner, target, lineage string) {
	t.Helper()
	fencedExec(t, st, `INSERT INTO session_receipts (session_id, profile, principal_id, request_id, route, target_id, entry_json, policy_json,
		lineage_json, created_at) VALUES (?, 'default', 'uid:7', 'req', 'route:' || ?, ?, '{}', '{}', NULLIF(?, ''), 1)`, owner, owner, target, lineage)
}

// endsOneWrite runs fn and fails the test unless it commits exactly one store write.
func endsOneWrite(t *testing.T, st *store, what string, call func()) {
	t.Helper()
	before := st.writes.Load()
	call()
	if n := st.writes.Load() - before; n != 1 {
		t.Fatalf("%s committed %d writes, want 1", what, n)
	}
}

// Viewer close operations overwrite records, require exact match on forget, enforce the epoch fence, and return sorted results.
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
			t.Fatalf("close forgotten under stale epoch %s", stale)
		}
	}
	if record, found, err := st.ViewerClose(ctx, "chat"); err != nil || !found || record != second {
		t.Fatalf("ViewerClose = %q, %v, %v, want newer record", record, found, err)
	}
	want := []authority.StoredClose{{Session: "alpha", Record: first}, {Session: "chat", Record: second}}
	if closes, err := st.ViewerCloses(ctx); err != nil || !slices.Equal(closes, want) {
		t.Fatalf("ViewerCloses = %v, %v, want %v", closes, err, want)
	}
	if forgot, err := st.ForgetViewerClose(ctx, epoch, "chat", first); err != nil || forgot {
		t.Fatalf("forgetting superseded close = %v, %v", forgot, err)
	}
	endsOneWrite(t, st, "forgetting a close", func() {
		if forgot, err := st.ForgetViewerClose(ctx, epoch, "chat", second); err != nil || !forgot {
			t.Fatalf("forgetting stored close = %v, %v", forgot, err)
		}
	})
	if record, found, err := st.ViewerClose(ctx, "chat"); err != nil || found || record != "" {
		t.Fatalf("ViewerClose after forget = %q, %v, %v", record, found, err)
	}
	if forgot, err := st.ForgetViewerClose(ctx, epoch, "chat", second); err != nil || forgot {
		t.Fatalf("second forget = %v, %v", forgot, err)
	}
	if closes, err := st.ViewerCloses(ctx); err != nil || !slices.Equal(closes, want[:1]) {
		t.Fatalf("ViewerCloses after forget = %v, %v, want %v", closes, err, want[:1])
	}
}

// ForgetFinishedViewerCloses deletes closes if their non-compaction target ended without pending work and respects the epoch fence.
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
		t.Fatalf("ForgetFinishedViewerCloses = %d, want 2", forgot)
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
		t.Fatalf("remaining closes = %v, want %v", kept, want)
	}
	if forgot, err := st.ForgetFinishedViewerCloses(ctx, epoch); err != nil || forgot != 0 {
		t.Fatalf("second ForgetFinishedViewerCloses = %d, %v", forgot, err)
	}
}

// PendingLedgerStatus returns the status of any non-terminal admission or worker execution for key, or empty if idle or missing.
func TestPendingLedgerStatusReadsUnsettledWork(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	for _, id := range []string{"idle", "settled", "queued", "both", "worker"} {
		endsSession(t, st, id, "", "")
	}
	ledgerInsert(t, st, "settled-input", "settled", "[]", "terminal", "completed", 1, 1)
	endsWorker(t, st, "settled-run", "settled", "terminal")
	ledgerInsert(t, st, "queued-input", "queued", "[]", "queued", "", 1, nil)
	ledgerInsert(t, st, "both-input", "both", "[]", "started", "", 1, 1)
	endsWorker(t, st, "both-run", "both", "running")
	endsWorker(t, st, "worker-run", "worker", "unknown")
	for key, want := range map[string]string{"idle": "", "settled": "", "queued": "queued", "both": "started", "worker": "unknown",
		"missing": ""} {
		if got, err := st.PendingLedgerStatus(ctx, key); err != nil || got != want {
			t.Errorf("PendingLedgerStatus(%s) = %q, %v, want %q", key, got, err, want)
		}
	}
}

// pendingProbe uses index seeks on (session_id, status) in admissions and worker_executions without scanning finished history.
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
		t.Fatalf("pendingProbe query plan = %s, want index seek on (session_id, status) in both tables", strings.Join(steps, "; "))
	}
}

// EndUnlessLedgerBusy blocks on pending work across session, key, local chat_id, or lineage, bumps generation once on reset, and treats missing or ended sessions as true.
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
	endsOneWrite(t, st, "an end blocked by the ledger", func() { free = end("view", "", "tui_close") })
	if free || ended("view") != ":0" {
		t.Fatalf("EndUnlessLedgerBusy over queued input = %v, state=%q", free, ended("view"))
	}
	fencedExec(t, st, `UPDATE admissions SET status = 'terminal', outcome = 'cancelled', settled_at = 2 WHERE admission_id = 'view-input'`)
	endsOneWrite(t, st, "an end the ledger allows", func() { free = end("view", "", "tui_close") })
	if !free || ended("view") != "tui_close:1" {
		t.Fatalf("EndUnlessLedgerBusy after settling = %v, state=%q", free, ended("view"))
	}
	stamp := fencedText(t, st, `SELECT ended_at FROM sessions WHERE id = 'view'`)
	if !end("view", "", "other") || ended("view") != "tui_close:1" || fencedText(t, st, `SELECT ended_at FROM sessions WHERE id = 'view'`) != stamp {
		t.Fatalf("duplicate end mutated state to %q", ended("view"))
	}
	if !end("missing", "", "tui_close") {
		t.Fatal("EndUnlessLedgerBusy on missing session returned false")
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
			t.Errorf("end(%s, %q) bypassed active conversation work", held[0], held[1])
		}
	}
	for _, id := range []string{"stray", "by-plain", "beside-broken"} {
		if !end(id, "", "tui_close") || ended(id) != "tui_close:1" {
			t.Errorf("end(%s) blocked on unrelated conversation: %q", id, ended(id))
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
			t.Fatalf("after ending %s (%s): generation=%s, want %s", step.id, step.reason, generation(), step.want)
		}
	}
	endsSession(t, st, "keyless", "", "")
	if !end("keyless", "", sessions.EndReset) || fencedText(t, st, `SELECT COUNT(*) FROM conversation_generations`) != "1" {
		t.Fatal("resetting unkeyed session created a conversation generation")
	}

	endsSession(t, st, "torn", "chat-key", "")
	fencedExec(t, st, `UPDATE sessions SET surface = 'telegram' WHERE id = 'torn'`)
	endsBumpRefused(t, st, true)
	if _, err := st.EndUnlessLedgerBusy(ctx, "torn", "", sessions.EndReset); err == nil {
		t.Fatal("end succeeded despite rejected conversation generation bump")
	}
	if ended("torn") != ":0" || generation() != "2" {
		t.Fatalf("failed end left state=%q generation=%s", ended("torn"), generation())
	}
	endsBumpRefused(t, st, false)
	if !end("torn", "", sessions.EndReset) || ended("torn") != sessions.EndReset+":1" || generation() != "3" {
		t.Fatalf("end after retry left state=%q generation=%s", ended("torn"), generation())
	}
}

// endsBumpRefused installs triggers that reject conversation_generations writes when refused is non-zero.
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

// EndAfterSettlement requires live owned epoch, matching generation/admission, and idle ledger, bumps generation on reset, and returns false otherwise.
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
		{"a missing session", "absent", "hook-turn", fence, epoch},
		{"another admission", "hook", "other-turn", fence, epoch},
		{"another admission epoch", "hook", "hook-turn", authority.Fence{Epoch: epoch + 5, Generation: 3}, epoch},
		{"another generation", "hook", "hook-turn", authority.Fence{Epoch: epoch, Generation: 4}, epoch},
		{"another process's epoch", "hook", "hook-turn", fence, theirs},
		{"an epoch nobody began", "hook", "hook-turn", fence, theirs + 10},
	} {
		if settle(miss.epoch, miss.session, miss.admission, miss.fence, "webhook_complete") {
			t.Fatalf("%s ended the session", miss.what)
		}
	}
	ledgerInsert(t, st, "hook-next", "hook", "[]", "queued", "", 1, nil)
	if settle(epoch, "hook", "hook-turn", fence, "webhook_complete") {
		t.Fatal("pending input allowed EndAfterSettlement")
	}
	fencedExec(t, st, `UPDATE admissions SET status = 'terminal', outcome = 'cancelled', settled_at = 2 WHERE admission_id = 'hook-next'`)
	endsWorker(t, st, "hook-run", "hook", "running")
	if settle(epoch, "hook", "hook-turn", fence, "webhook_complete") {
		t.Fatal("running worker allowed EndAfterSettlement")
	}
	fencedExec(t, st, `UPDATE worker_executions SET status = 'terminal' WHERE execution_id = 'hook-run'`)
	if fencedText(t, st, `SELECT ended_at IS NULL FROM sessions WHERE id = 'hook'`) != "1" {
		t.Fatal("refused EndAfterSettlement modified ended_at")
	}
	var ended bool
	endsOneWrite(t, st, "the end after a settlement", func() { ended = settle(epoch, "hook", "hook-turn", fence, "webhook_complete") })
	if !ended || fencedText(t, st, `SELECT end_reason FROM sessions WHERE id = 'hook'`) != "webhook_complete" {
		t.Fatal("EndAfterSettlement did not end idle session")
	}
	if settle(epoch, "hook", "hook-turn", fence, "webhook_complete") {
		t.Fatal("EndAfterSettlement ended an already-ended session")
	}

	earlier := settledTurn("fenced")
	newer := begunEpoch(t, st, "owner again")
	if settle(epoch, "fenced", "fenced-turn", earlier, sessions.EndReset) {
		t.Fatal("retired epoch allowed EndAfterSettlement")
	}
	endsBumpRefused(t, st, true)
	if _, err := st.EndAfterSettlement(ctx, newer, "fenced", "fenced-turn", earlier, sessions.EndReset); err == nil {
		t.Fatal("end succeeded despite rejected conversation generation bump")
	}
	if fencedText(t, st, `SELECT ended_at IS NULL FROM sessions WHERE id = 'fenced'`) != "1" {
		t.Fatal("failed EndAfterSettlement wrote ended_at")
	}
	endsBumpRefused(t, st, false)
	if !settle(newer, "fenced", "fenced-turn", earlier, sessions.EndReset) {
		t.Fatal("settlement under prior epoch failed to end under newer epoch")
	}
	if got := fencedText(t, st, `SELECT generation FROM conversation_generations WHERE source = 'tui' AND session_key = 'fenced-key'`); got != "1" {
		t.Fatalf("reset generation = %q, want 1", got)
	}
	if got := fencedText(t, st, `SELECT COUNT(*) FROM conversation_generations WHERE session_key = 'hook-key'`); got != "0" {
		t.Fatalf("non-reset end created conversation_generations rows: %s", got)
	}
}
