package sessions

import (
	"database/sql"
	"errors"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// Verifies that holderLives only treats structured process-key holders from ended processes as dead.
func TestHolderLivesOnlyJudgesANamedProcess(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	other, _ := openTestStore(t, dir)
	gone := endedKey(t, dir)
	for _, c := range []struct {
		name   string
		holder string
		want   bool
	}{
		{"this process", authority.LeaseHolder(st.self(), "compress"), true},
		{"another running process", authority.LeaseHolder(other.self(), "turn"), true},
		{"an ended process", authority.LeaseHolder(gone, "compress"), false},
		{"unstructured holder", "compress-worker", true},
		{"non-process prefix before colon", "worker:compress", true},
		{"empty holder", "", true},
	} {
		if got := st.holderLives(c.holder); got != c.want {
			t.Errorf("holderLives(%q) for %s = %v, want %v", c.holder, c.name, got, c.want)
		}
	}
}

// guardedIn runs guard inside a store write transaction and returns guard's error while committing any stale lock or lease deletions.
func guardedIn(t *testing.T, st *store, guard func(tx *sql.Tx) error) error {
	t.Helper()
	var verdict error
	if err := st.write(t.Context(), func(tx *sql.Tx) error {
		verdict = guard(tx)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return verdict
}

// walkSession inserts a tui session with parent, relation, and optional end reason.
func walkSession(t *testing.T, st *store, id, parent, relation, reason string) {
	t.Helper()
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, parent_session_id, relation, started_at, ended_at, end_reason)
		VALUES (?, 'default', 'tui', 'tui', NULLIF(?, ''), ?, 1, CASE WHEN ? = '' THEN NULL ELSE 2 END, NULLIF(?, ''))`, id, parent, relation,
		reason, reason)
}

// footprintIs asserts that DeleteFootprint returns exact ordered targets and unordered children.
func footprintIs(t *testing.T, st *store, id string, targets []string, children ...string) {
	t.Helper()
	footprint, err := st.DeleteFootprint(t.Context(), id, nil)
	if err != nil || !slices.Equal(footprint.Targets, targets) ||
		!slices.Equal(slices.Sorted(slices.Values(footprint.Children)), slices.Sorted(slices.Values(children))) {
		t.Fatalf("DeleteFootprint(%s) = %+v, %v, want targets %v and children %v", id, footprint, err, targets, children)
	}
}

// Verifies that live-work guards distinguish queued, active, and unknown-outcome work across all sessions.
func TestGuardsRefuseLiveWork(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	for _, id := range []string{"idle", "queued", "started", "unknown", "registered", "running", "lost"} {
		endsSession(t, st, id, "", "")
	}
	ledgerInsert(t, st, "idle-input", "idle", "[]", "terminal", "completed", 1, 1)
	endsWorker(t, st, "idle-run", "idle", "terminal")
	ledgerInsert(t, st, "queued-input", "queued", "[]", "queued", "", 1, nil)
	ledgerInsert(t, st, "started-input", "started", "[]", "started", "", 1, 1)
	ledgerInsert(t, st, "unknown-input", "unknown", "[]", "unknown", "", 1, 1)
	endsWorker(t, st, "registered-run", "registered", "registered")
	endsWorker(t, st, "running-run", "running", "running")
	endsWorker(t, st, "lost-run", "lost", "unknown")
	guards := map[string]func(tx *sql.Tx, ids ...string) error{
		"requireNotExecuting":      func(tx *sql.Tx, ids ...string) error { return requireNotExecuting(ctx, tx, ids...) },
		"requireTargetAdvanceable": func(tx *sql.Tx, ids ...string) error { return st.requireTargetAdvanceable(ctx, tx, ids...) },
		"requireIdle":              func(tx *sql.Tx, ids ...string) error { return st.requireIdle(ctx, tx, ids...) },
	}
	for name, guard := range guards {
		verdict := func(ids ...string) error {
			t.Helper()
			return guardedIn(t, st, func(tx *sql.Tx) error { return guard(tx, ids...) })
		}
		if err := verdict("idle", "missing"); err != nil {
			t.Fatalf("%s rejected settled work: %v", name, err)
		}
		queued := verdict("idle", "queued")
		switch {
		case name == "requireIdle":
			refusedWith(t, queued, fault.ReasonSessionBusy, name+" on queued input")
		case queued != nil:
			t.Fatalf("%s rejected queued input: %v", name, queued)
		}
		for _, busy := range []string{"started", "registered", "running"} {
			err := verdict("idle", busy)
			refusedWith(t, err, fault.ReasonSessionBusy, name+" on "+busy+" work")
			if refusal, _ := fault.Refused(err); refusal.Field != "session_id" {
				t.Fatalf("%s refused field %q, want session_id", name, refusal.Field)
			}
		}
		for _, ids := range [][]string{{"unknown"}, {"lost"}, {"running", "lost"}, {"lost", "running"}, {"started", "idle", "unknown"}} {
			refusedWith(t, verdict(ids...), fault.ReasonUnknownExecution, name+" on "+ids[len(ids)-1])
		}
	}
}

// Verifies that requireUnleased checks live locks, conversation turn leases, process ownership, and prunes stale locks and leases.
func TestRequireUnleasedRefusesLiveLocksAndLeases(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	st, _ := openTestStore(t, dir)
	other, _ := openTestStore(t, dir)
	live, ended := authority.LeaseHolder(other.self(), "work"), authority.LeaseHolder(endedKey(t, dir), "work")
	later := now() + 3600
	unleased := func(id string) error {
		t.Helper()
		return guardedIn(t, st, func(tx *sql.Tx) error { return st.requireUnleased(ctx, tx, id) })
	}
	lock := func(session, holder string, expires float64) {
		t.Helper()
		fencedExec(t, st, `INSERT OR REPLACE INTO compression_locks (session_id, holder, acquired_at, expires_at) VALUES (?, ?, 1, ?)`, session,
			holder, expires)
	}
	lease := func(conversation, holder string, expires float64) {
		t.Helper()
		fencedExec(t, st, `INSERT OR REPLACE INTO session_turn_leases (conversation_id, holder, acquired_at, expires_at) VALUES (?, ?, 1, ?)`,
			conversation, holder, expires)
	}
	holderOf := func(table, column, key string) string {
		t.Helper()
		return fencedText(t, st, `SELECT COALESCE((SELECT holder FROM `+table+` WHERE `+column+` = ?), '')`, key)
	}

	endsSession(t, st, "locked", "", "")
	for _, held := range []string{live, "compress-worker"} {
		lock("locked", held, later)
		if err := unleased("locked"); !errors.Is(err, fault.ErrCompressionInProgress) || holderOf("compression_locks", "session_id", "locked") != held {
			t.Fatalf("live compression lock %q returned %v", held, err)
		}
	}
	for _, stale := range []struct {
		holder  string
		expires float64
	}{{live, now() - 1}, {ended, later}} {
		lock("locked", stale.holder, stale.expires)
		if err := unleased("locked"); err != nil || holderOf("compression_locks", "session_id", "locked") != "" {
			t.Fatalf("stale compression lock %q returned %v and was not pruned", stale.holder, err)
		}
	}

	endsSession(t, st, "leased", "", "")
	fencedExec(t, st, `UPDATE sessions SET conversation_id = 'conv-1' WHERE id = 'leased'`)
	lease("leased", live, later)
	if err := unleased("leased"); err != nil {
		t.Fatalf("lease on session ID instead of conversation ID returned %v", err)
	}
	lease("conv-1", live, later)
	if err := unleased("leased"); !errors.Is(err, fault.ErrTurnLeaseLost) || holderOf("session_turn_leases", "conversation_id", "conv-1") != live {
		t.Fatalf("live conversation turn lease returned %v", err)
	}
	for _, stale := range []struct {
		holder  string
		expires float64
	}{{live, now() - 1}, {ended, later}} {
		lease("conv-1", stale.holder, stale.expires)
		if err := unleased("leased"); err != nil || holderOf("session_turn_leases", "conversation_id", "conv-1") != "" {
			t.Fatalf("stale turn lease %q returned %v and was not pruned", stale.holder, err)
		}
	}

	endsSession(t, st, "both", "", "")
	lock("both", live, later)
	lease("both", live, later)
	if err := unleased("both"); !errors.Is(err, fault.ErrCompressionInProgress) {
		t.Fatalf("concurrent lock and lease returned %v, want ErrCompressionInProgress first", err)
	}
	fencedExec(t, st, `UPDATE sessions SET ended_at = 2, end_reason = ? WHERE id = 'both'`, sessions.EndCompression)
	if err := unleased("both"); err != nil || holderOf("compression_locks", "session_id", "both") != live {
		t.Fatalf("compression-ended session returned %v", err)
	}
	if err := unleased("missing"); err != nil {
		t.Fatalf("missing session returned %v", err)
	}
	theirs := authoritySession(t, other)
	var elsewhere *sessions.Elsewhere
	if err := unleased(theirs); !errors.As(err, &elsewhere) || elsewhere.Session != theirs {
		t.Fatalf("session owned by another live process returned %v", err)
	}

	endsSession(t, st, "advance", "", "")
	ledgerInsert(t, st, "advance-input", "advance", "[]", "queued", "", 1, nil)
	lock("advance", live, later)
	if err := guardedIn(t, st, func(tx *sql.Tx) error { return st.requireTargetAdvanceable(ctx, tx, "advance") }); !errors.Is(err,
		fault.ErrCompressionInProgress) {
		t.Fatalf("target advance with queued input and live lock returned %v", err)
	}
	err := guardedIn(t, st, func(tx *sql.Tx) error { return st.requireIdle(ctx, tx, "advance") })
	refusedWith(t, err, fault.ReasonSessionBusy, "requireIdle with queued input and live lock")
}

// Verifies compressionStep ranking across compressed, open, message-active, and untrusted-timestamp continuations.
func TestCompressionStepTakesTheFreshestContinuation(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	step := func(parent string) string {
		t.Helper()
		next, err := compressionStep(t.Context(), readDB(t, st), parent)
		if err != nil {
			t.Fatal(err)
		}
		// Forward chain traversal must select the same continuation.
		chain, err := chainFrom(t.Context(), readDB(t, st), parent)
		if err != nil {
			t.Fatal(err)
		}
		walked := ""
		if len(chain) > 1 {
			walked = chain[1]
		}
		if walked != next {
			t.Fatalf("chainFrom(%s) stepped to %q, compressionStep returned %q", parent, walked, next)
		}
		return next
	}
	walkSession(t, st, "p", "", "", sessions.EndCompression)
	walkSession(t, st, "p-messaged", "p", sessions.RelationContinuation, "")
	walkSession(t, st, "p-garbled", "p", sessions.RelationContinuation, "")
	fencedExec(t, st, `UPDATE sessions SET started_at = 10 WHERE id = 'p-messaged'`)
	fencedExec(t, st, `UPDATE sessions SET started_at = 20, last_activity_at = 9e12 WHERE id = 'p-garbled'`)
	fencedExec(t, st, `INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('p-messaged', 'user', 'hello', 100, 'step-1')`)
	if got := step("p"); got != "p-messaged" {
		t.Fatalf("step with newer message and untrusted activity = %q, want p-messaged", got)
	}
	fencedExec(t, st, `UPDATE sessions SET last_activity_at = 200 WHERE id = 'p-garbled'`)
	if got := step("p"); got != "p-garbled" {
		t.Fatalf("step with newer activity = %q, want p-garbled", got)
	}
	walkSession(t, st, "p-compressed", "p", sessions.RelationContinuation, sessions.EndCompression)
	if got := step("p"); got != "p-compressed" {
		t.Fatalf("step with compressed continuation = %q, want p-compressed", got)
	}
	walkSession(t, st, "q", "", "", sessions.EndCompression)
	walkSession(t, st, "q-branch", "q", sessions.RelationBranch, "")
	walkSession(t, st, "r", "", "", sessions.EndCompression)
	walkSession(t, st, "r-a", "r", sessions.RelationContinuation, "")
	walkSession(t, st, "r-b", "r", sessions.RelationContinuation, "")
	for parent, want := range map[string]string{"p-messaged": "", "q": "", "r": "r-b", "missing": ""} {
		if got := step(parent); got != want {
			t.Errorf("step(%s) = %q, want %q", parent, got, want)
		}
	}
}

// Verifies DeleteFootprint traversal across compression chains, local receipt segments, subagent trees, and invalid receipts.
func TestDeleteFootprintWalksChainsSegmentsAndDelegates(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	walkSession(t, st, "lone", "", "", "")
	walkSession(t, st, "root", "", "", sessions.EndCompression)
	walkSession(t, st, "tip", "root", sessions.RelationContinuation, "")
	walkSession(t, st, "forked", "root", sessions.RelationBranch, "")
	walkSession(t, st, "branch", "tip", sessions.RelationBranch, "")
	walkSession(t, st, "lead", "", "", "")
	walkSession(t, st, "del", "lead", sessions.RelationSubagent, "")
	walkSession(t, st, "del-kid", "del", sessions.RelationSubagent, "")
	walkSession(t, st, "lead-branch", "lead", sessions.RelationBranch, "")
	walkSession(t, st, "boss", "", "", "")
	walkSession(t, st, "helper", "boss", sessions.RelationSubagent, sessions.EndCompression)
	walkSession(t, st, "helper-2", "helper", sessions.RelationContinuation, sessions.EndCompression)
	walkSession(t, st, "helper-3", "helper-2", sessions.RelationContinuation, "")
	walkSession(t, st, "ancestor", "", "", "")
	walkSession(t, st, "based", "ancestor", sessions.RelationBranch, sessions.EndCompression)
	walkSession(t, st, "based-tip", "based", sessions.RelationContinuation, "")

	footprintIs(t, st, "lone", []string{"lone"})
	footprintIs(t, st, "missing", []string{"missing"})
	footprintIs(t, st, "root", []string{"root", "tip"}, "tip", "forked", "branch")
	footprintIs(t, st, "tip", []string{"tip", "root"}, "tip", "forked", "branch")
	footprintIs(t, st, "forked", []string{"forked"})
	footprintIs(t, st, "branch", []string{"branch"})
	footprintIs(t, st, "lead", []string{"lead", "del", "del-kid"}, "del", "del-kid", "lead-branch")
	footprintIs(t, st, "del", []string{"del", "del-kid"}, "del-kid")
	footprintIs(t, st, "boss", []string{"boss", "helper", "helper-2", "helper-3"}, "helper", "helper-2", "helper-3")
	footprintIs(t, st, "helper-3", []string{"helper-3", "helper", "helper-2"}, "helper-2", "helper-3")
	footprintIs(t, st, "based", []string{"based", "based-tip"}, "based-tip")
	footprintIs(t, st, "based-tip", []string{"based-tip", "based"}, "based-tip")

	epoch := begunEpoch(t, st, "walk")
	owner := reservedLocal(t, st, epoch, localBinding("req-walk")).Session
	segment := "local-walk-segment"
	if err := (bindings{st}).ResetTarget(ctx, epoch, owner, bindingEntry(segment)); err != nil {
		t.Fatal(err)
	}
	footprintIs(t, st, owner, []string{owner, segment}, segment)
	footprintIs(t, st, segment, []string{segment, owner}, segment)

	walkSession(t, st, "bad", "", "", "")
	endsReceipt(t, st, "bad", "bad", "")
	_, err := st.DeleteFootprint(ctx, "bad", nil)
	refusedWith(t, err, fault.ReasonStorageUnavailable, "receipt with unverified creation ID")
	walkSession(t, st, "broken", "", "", "")
	endsReceipt(t, st, "broken", "broken", `{"lineage":"no list"}`)
	walkSession(t, st, "beside-broken", "", "", "")
	fencedExec(t, st, `UPDATE sessions SET chat_id = 'broken' WHERE id = 'beside-broken'`)
	footprintIs(t, st, "beside-broken", []string{"beside-broken"})
	_, err = st.DeleteFootprint(ctx, "broken", nil)
	refusedWith(t, err, fault.ReasonStorageUnavailable, "receipt with non-list lineage")
}
