package sessions

import (
	"database/sql"
	"errors"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// A lock or lease holder is judged dead only when it names a process that ended. A holder in another form names no process, so it
// stays live until its row expires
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
		{"a name without a colon", "compress-worker", true},
		{"text before the colon that is no process key", "worker:compress", true},
		{"an empty holder", "", true},
	} {
		if got := st.holderLives(c.holder); got != c.want {
			t.Errorf("holderLives(%q) for %s = %v, want %v", c.holder, c.name, got, c.want)
		}
	}
}

// guardedIn runs the guard inside one write of the store and returns what the guard answered, while the write commits what the guard
// wrote, so a refusal comes back at once and is not tried again behind a summary lock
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

// walkSession inserts a session on the tui surface with the parent and the relation, ended for the reason when one is given
func walkSession(t *testing.T, st *store, id, parent, relation, reason string) {
	t.Helper()
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, parent_session_id, relation, started_at, ended_at, end_reason)
		VALUES (?, 'default', 'tui', 'tui', NULLIF(?, ''), ?, 1, CASE WHEN ? = '' THEN NULL ELSE 2 END, NULLIF(?, ''))`, id, parent, relation,
		reason, reason)
}

// footprintIs fails the test unless the footprint of the session has exactly the targets, in their order, and the children, in any order
func footprintIs(t *testing.T, st *store, id string, targets []string, children ...string) {
	t.Helper()
	footprint, err := st.DeleteFootprint(t.Context(), id, nil)
	if err != nil || !slices.Equal(footprint.Targets, targets) ||
		!slices.Equal(slices.Sorted(slices.Values(footprint.Children)), slices.Sorted(slices.Values(children))) {
		t.Fatalf("DeleteFootprint(%s) = %+v, %v, want the targets %v and the children %v", id, footprint, err, targets, children)
	}
}

// The guards refuse live work on any of the sessions they are given: requireNotExecuting and requireTargetAdvanceable let a queued input
// through, because it waits for whatever target a change publishes, and requireIdle refuses it too. A started input and a registered or
// running worker refuse session_busy, work of unknown outcome refuses unknown_execution whatever order the sessions come in, every
// refusal names the field session_id, and settled work passes (upstream require_not_executing, require_target_advanceable, require_idle;
// test_target_advance_allows_queued_follower_and_refuses_started_head, test_delete_refuses_outstanding_descendant_obligations)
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
			t.Fatalf("%s over settled work refused: %v", name, err)
		}
		queued := verdict("idle", "queued")
		switch {
		case name == "requireIdle":
			refusedWith(t, queued, fault.ReasonSessionBusy, name+" over a queued input")
		case queued != nil:
			t.Fatalf("%s refused a queued input: %v", name, queued)
		}
		for _, busy := range []string{"started", "registered", "running"} {
			err := verdict("idle", busy)
			refusedWith(t, err, fault.ReasonSessionBusy, name+" over "+busy+" work")
			if refusal, _ := fault.Refused(err); refusal.Field != "session_id" {
				t.Fatalf("%s names the field %q", name, refusal.Field)
			}
		}
		for _, ids := range [][]string{{"unknown"}, {"lost"}, {"running", "lost"}, {"lost", "running"}, {"started", "idle", "unknown"}} {
			refusedWith(t, verdict(ids...), fault.ReasonUnknownExecution, name+" over "+ids[len(ids)-1])
		}
	}
}

// The transcript guard refuses a live summary lock first and then a live turn lease keyed on the conversation of the session, deletes a
// lock or lease that expired or whose holder's process ended, keeps one whose holder names no process until it expires, skips a session
// that compression ended and a missing one, and refuses a session another live process runs. requireIdle reads the work before the
// leases, and requireTargetAdvanceable lets a queued input through to the lock (upstream _require_transcript_unleased,
// _check_transcript_write_guards, _stale_holder)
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
			t.Fatalf("a live summary lock of %q answered %v", held, err)
		}
	}
	for _, stale := range []struct {
		holder  string
		expires float64
	}{{live, now() - 1}, {ended, later}} {
		lock("locked", stale.holder, stale.expires)
		if err := unleased("locked"); err != nil || holderOf("compression_locks", "session_id", "locked") != "" {
			t.Fatalf("a stale summary lock of %q answered %v and stayed", stale.holder, err)
		}
	}

	endsSession(t, st, "leased", "", "")
	fencedExec(t, st, `UPDATE sessions SET conversation_id = 'conv-1' WHERE id = 'leased'`)
	lease("leased", live, later)
	if err := unleased("leased"); err != nil {
		t.Fatalf("a lease on the session id of a session in another conversation answered %v", err)
	}
	lease("conv-1", live, later)
	if err := unleased("leased"); !errors.Is(err, fault.ErrTurnLeaseLost) || holderOf("session_turn_leases", "conversation_id", "conv-1") != live {
		t.Fatalf("a live turn lease on the conversation answered %v", err)
	}
	for _, stale := range []struct {
		holder  string
		expires float64
	}{{live, now() - 1}, {ended, later}} {
		lease("conv-1", stale.holder, stale.expires)
		if err := unleased("leased"); err != nil || holderOf("session_turn_leases", "conversation_id", "conv-1") != "" {
			t.Fatalf("a stale turn lease of %q answered %v and stayed", stale.holder, err)
		}
	}

	endsSession(t, st, "both", "", "")
	lock("both", live, later)
	lease("both", live, later)
	if err := unleased("both"); !errors.Is(err, fault.ErrCompressionInProgress) {
		t.Fatalf("a live lock and a live lease answered %v, want the summary lock first", err)
	}
	fencedExec(t, st, `UPDATE sessions SET ended_at = 2, end_reason = ? WHERE id = 'both'`, sessions.EndCompression)
	if err := unleased("both"); err != nil || holderOf("compression_locks", "session_id", "both") != live {
		t.Fatalf("a session that compression ended answered %v", err)
	}
	if err := unleased("missing"); err != nil {
		t.Fatalf("a missing session answered %v", err)
	}
	theirs := authoritySession(t, other)
	var elsewhere *sessions.Elsewhere
	if err := unleased(theirs); !errors.As(err, &elsewhere) || elsewhere.Session != theirs {
		t.Fatalf("a session another live process runs answered %v", err)
	}

	endsSession(t, st, "advance", "", "")
	ledgerInsert(t, st, "advance-input", "advance", "[]", "queued", "", 1, nil)
	lock("advance", live, later)
	if err := guardedIn(t, st, func(tx *sql.Tx) error { return st.requireTargetAdvanceable(ctx, tx, "advance") }); !errors.Is(err,
		fault.ErrCompressionInProgress) {
		t.Fatalf("a target advance past a queued input to a live lock answered %v", err)
	}
	err := guardedIn(t, st, func(tx *sql.Tx) error { return st.requireIdle(ctx, tx, "advance") })
	refusedWith(t, err, fault.ReasonSessionBusy, "the idle guard over a queued input and a live lock")
}

// The next step of a compression chain is the continuation that compression ended again, then an open one, then the most recent: the
// newer of its last activity and its newest message, its start when it has neither, where a time past the window of trusted times, such
// as one salvaged from a damaged page, counts as none; then the latest started and the greatest id. An open session and a parent whose
// only child is a branch have no step (upstream _CHAIN_STEP_SQL, _sql_session_last_active, _sql_freshest_of)
func TestCompressionStepTakesTheFreshestContinuation(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	step := func(parent string) string {
		t.Helper()
		next, err := compressionStep(t.Context(), readDB(t, st), parent)
		if err != nil {
			t.Fatal(err)
		}
		// The walk of a chain forward from the parent takes the same step
		chain, err := chainFrom(t.Context(), readDB(t, st), parent)
		if err != nil {
			t.Fatal(err)
		}
		walked := ""
		if len(chain) > 1 {
			walked = chain[1]
		}
		if walked != next {
			t.Fatalf("the walk forward from %s steps to %q and the delete walk to %q", parent, walked, next)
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
		t.Fatalf("the step past a newer message and an untrusted activity time is %q", got)
	}
	fencedExec(t, st, `UPDATE sessions SET last_activity_at = 200 WHERE id = 'p-garbled'`)
	if got := step("p"); got != "p-garbled" {
		t.Fatalf("the step past a newer last activity is %q", got)
	}
	walkSession(t, st, "p-compressed", "p", sessions.RelationContinuation, sessions.EndCompression)
	if got := step("p"); got != "p-compressed" {
		t.Fatalf("the step past a continuation compression ended is %q", got)
	}
	walkSession(t, st, "q", "", "", sessions.EndCompression)
	walkSession(t, st, "q-branch", "q", sessions.RelationBranch, "")
	walkSession(t, st, "r", "", "", sessions.EndCompression)
	walkSession(t, st, "r-a", "r", sessions.RelationContinuation, "")
	walkSession(t, st, "r-b", "r", sessions.RelationContinuation, "")
	for parent, want := range map[string]string{"p-messaged": "", "q": "", "r": "r-b", "missing": ""} {
		if got := step(parent); got != want {
			t.Errorf("the step from %s is %q, want %q", parent, got, want)
		}
	}
}

// The delete walk reaches a lone or missing session alone; a compression chain whole from either end, the named session first and the
// rest sorted; a delegated subtree at every depth with the compression chain of a delegated session, but never a branch or the session a
// branch came from; and a local conversation whole from its creation id or from a segment. The children are every session whose parent
// is a target. A local receipt whose lineage does not validate refuses storage_unavailable, and a receipt under the chat id of a session
// whose stored lineage is no list is not that session's conversation (upstream delete_targets, delete_footprint, _continuation_edges,
// local_lineage_owner; test_delete_footprint_contract.py, test_runtime_destructive_mutations.py
// test_idle_delete_takes_every_delegate_and_fork_continuation)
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
	refusedWith(t, err, fault.ReasonStorageUnavailable, "the walk over a receipt whose creation id derives from nothing")
	walkSession(t, st, "broken", "", "", "")
	endsReceipt(t, st, "broken", "broken", `{"lineage":"no list"}`)
	walkSession(t, st, "beside-broken", "", "", "")
	fencedExec(t, st, `UPDATE sessions SET chat_id = 'broken' WHERE id = 'beside-broken'`)
	footprintIs(t, st, "beside-broken", []string{"beside-broken"})
	_, err = st.DeleteFootprint(ctx, "broken", nil)
	refusedWith(t, err, fault.ReasonStorageUnavailable, "the walk over a receipt whose own lineage is no list")
}
