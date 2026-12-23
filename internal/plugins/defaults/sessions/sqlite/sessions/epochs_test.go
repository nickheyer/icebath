package sessions

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// fencedExec executes a SQL statement inside a write transaction and fails the test on error.
func fencedExec(t *testing.T, st *store, query string, args ...any) {
	t.Helper()
	err := st.write(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), query, args...)
		return err
	})
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// fencedText returns a single scalar string from query (empty for NULL) and fails the test on error.
func fencedText(t *testing.T, st *store, query string, args ...any) string {
	t.Helper()
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	var value sql.NullString
	if err := db.QueryRowContext(t.Context(), query, args...).Scan(&value); err != nil {
		t.Fatalf("%s %v: %v", query, args, err)
	}
	return value.String
}

// fenceIn runs the epoch fence inside a write transaction.
func fenceIn(t *testing.T, st *store, epoch authority.Epoch) error {
	t.Helper()
	return st.write(t.Context(), func(tx *sql.Tx) error { return st.fence(t.Context(), tx, epoch) })
}

// staleEpoch asserts err is a StaleEpoch refusal.
func staleEpoch(t *testing.T, err error, what string) {
	t.Helper()
	var stale *fault.Stale
	if !errors.As(err, &stale) || stale.Kind != fault.StaleEpoch || !errors.Is(err, fault.ErrStaleEpoch) {
		t.Fatalf("%s: got %v, want the stale_epoch refusal", what, err)
	}
}

// begunEpoch starts a new epoch for st and fails the test on error.
func begunEpoch(t *testing.T, st *store, instance string) authority.Epoch {
	t.Helper()
	epoch, err := epochs{st}.BeginEpoch(t.Context(), instance)
	if err != nil {
		t.Fatalf("BeginEpoch(%q): %v", instance, err)
	}
	return epoch
}

// epochIs asserts the active epoch of st matches want (0 when absent).
func epochIs(t *testing.T, st *store, want authority.Epoch) {
	t.Helper()
	epoch, ok, err := epochs{st}.CurrentEpoch(t.Context())
	if err != nil || ok != (want != 0) || epoch != want {
		t.Fatalf("CurrentEpoch() = %d, %v, %v, want %d", epoch, ok, err, want)
	}
}

// Epochs monotonically increment from 1, validate instance_id and process identity, declare Fences, and fence only active epochs.
func TestBeginEpochNumbersFromOneAndCurrentEpochReadsIt(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	if !st.Capabilities().Fences {
		t.Fatal("store does not declare Fences capability")
	}
	epochIs(t, st, 0)
	first, second := begunEpoch(t, st, "instance-a"), begunEpoch(t, st, "instance-b")
	if first != 1 || second != 2 {
		t.Fatalf("first two epochs = %d, %d; want 1, 2", first, second)
	}
	epochIs(t, st, second)
	for _, bad := range []string{"", strings.Repeat("x", 1025), "\xff"} {
		_, err := epochs{st}.BeginEpoch(t.Context(), bad)
		if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "instance_id" {
			t.Fatalf("BeginEpoch(%q) = %v, want invalid_params for instance_id", bad, err)
		}
	}
	epochIs(t, st, second)
	widest := begunEpoch(t, st, strings.Repeat("é", authority.IdentityMax))
	if err := fenceIn(t, st, widest); err != nil {
		t.Fatalf("fence rejected active epoch: %v", err)
	}
	staleEpoch(t, fenceIn(t, st, second), "the fence on a retired epoch")
	for _, never := range []authority.Epoch{0, -1, widest + 1} {
		staleEpoch(t, fenceIn(t, st, never), "the fence on epoch "+never.String())
	}
	keyless := epochs{&store{registry: &sessions.Registry{}}}
	if _, err := keyless.BeginEpoch(t.Context(), "instance"); !errors.Is(err, sessions.ErrNoProcess) {
		t.Fatalf("keyless BeginEpoch succeeded: %v", err)
	}
	if epoch, ok, err := keyless.CurrentEpoch(t.Context()); ok || epoch != 0 || err != nil {
		t.Fatalf("keyless CurrentEpoch = %d, %v, %v", epoch, ok, err)
	}
}

// BeginEpoch commits in a single write and leaves the active epoch untouched if the transaction fails after retiring an earlier epoch.
func TestBeginEpochIsOneWrite(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	var epoch authority.Epoch
	for _, instance := range []string{"first", "again"} {
		endsOneWrite(t, st, "BeginEpoch("+instance+")", func() { epoch = begunEpoch(t, st, instance) })
	}
	fencedExec(t, st, `CREATE TRIGGER epoch_begin_refused BEFORE INSERT ON runtime_epochs
		BEGIN SELECT RAISE(ABORT, 'the epoch was refused for the test'); END`)
	if _, err := (epochs{st}).BeginEpoch(t.Context(), "refused"); err == nil {
		t.Fatal("BeginEpoch succeeded despite injected trigger failure")
	}
	epochIs(t, st, epoch)
	if err := fenceIn(t, st, epoch); err != nil {
		t.Fatalf("failed BeginEpoch retired active epoch: %v", err)
	}
	fencedExec(t, st, `DROP TRIGGER epoch_begin_refused`)
	if next := begunEpoch(t, st, "after"); next <= epoch {
		t.Fatalf("epoch after failure = %d, want > %d", next, epoch)
	}
}

// Epochs are scoped per store database file.
func TestEpochsAreScopeLocal(t *testing.T) {
	t.Parallel()
	here, _ := openTestStore(t, t.TempDir())
	there, _ := openTestStore(t, t.TempDir())
	begunEpoch(t, here, "here")
	epochIs(t, there, 0)
}

// Concurrent live processes preserve each other's active epochs, sessions, and turns, while self-re-begin retires only the earlier epoch.
func TestAnotherProcessBeginLeavesThisEpochValid(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	first, _ := openTestStore(t, dir)
	second, _ := openTestStore(t, dir)
	mine := begunEpoch(t, first, "first")
	session, err := first.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Own(ctx, session.GetId()); err != nil {
		t.Fatal(err)
	}
	fencedExec(t, first, `INSERT INTO admissions (admission_id, request_id, principal_id, session_id, lineage_json, payload_json, payload_digest,
		intent, status, owner_epoch, generation, created_at) VALUES ('turn', 'r1', 'local:first', ?, '[]', '{}', 'd', 'queue', 'started', ?, 1, 1)`,
		session.GetId(), int64(mine))
	theirs := begunEpoch(t, second, "second")
	if theirs <= mine {
		t.Fatalf("second process epoch %d <= first %d", theirs, mine)
	}
	if err := fenceIn(t, first, mine); err != nil {
		t.Fatalf("other process's BeginEpoch fenced out live process: %v", err)
	}
	if err := fenceIn(t, second, theirs); err != nil {
		t.Fatalf("new epoch failed its own fence: %v", err)
	}
	staleEpoch(t, fenceIn(t, first, theirs), "this process writing with another process's epoch")
	staleEpoch(t, fenceIn(t, second, mine), "another process writing with this process's epoch")
	if status := fencedText(t, first, `SELECT status FROM admissions WHERE admission_id = 'turn'`); status != "started" {
		t.Fatalf("other process's BeginEpoch altered running turn to %s", status)
	}
	if owner := fencedText(t, first, `SELECT owner FROM sessions WHERE id = ?`, session.GetId()); owner != first.self() {
		t.Fatalf("other process's BeginEpoch moved session owner to %q", owner)
	}
	again := begunEpoch(t, first, "first again")
	if again <= theirs {
		t.Fatalf("re-begun epoch %d <= %d", again, theirs)
	}
	staleEpoch(t, fenceIn(t, first, mine), "a write with this process's earlier epoch")
	if err := fenceIn(t, second, theirs); err != nil {
		t.Fatalf("self re-begin fenced out live peer: %v", err)
	}
	epochIs(t, first, again)
	epochIs(t, second, theirs)
	if status := fencedText(t, first, `SELECT status FROM admissions WHERE admission_id = 'turn'`); status != "unknown" {
		t.Fatalf("earlier epoch turn status = %s, want unknown", status)
	}
	if owner := fencedText(t, first, `SELECT owner FROM sessions WHERE id = ?`, session.GetId()); owner != first.self() {
		t.Fatalf("self re-begin changed session owner to %q", owner)
	}
}

// BeginEpoch takeover from a dead process settles its admissions, executions, locks, leases, claims, and sessions while preserving live peers, delegations, subagents, and obligations.
func TestDeadHolderWriteIsStaleAfterTakeover(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	first, firstSelf := openTestStore(t, dir)
	second, _ := openTestStore(t, dir)
	third, _ := openTestStore(t, dir)
	dead, live := begunEpoch(t, first, "first"), begunEpoch(t, third, "third")
	gone, kept := first.self(), third.self()
	made := func(st *store) string {
		session, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app"})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Own(ctx, session.GetId()); err != nil {
			t.Fatal(err)
		}
		return session.GetId()
	}
	session, other := made(first), made(third)
	admit := func(id, session string, epoch authority.Epoch, status, outcome string, generation any) {
		fencedExec(t, first, `INSERT INTO admissions (admission_id, request_id, principal_id, session_id, lineage_json, payload_json, payload_digest,
			intent, status, outcome, owner_epoch, generation, created_at) VALUES (?, ?, 'local:p', ?, '[]', '{}', 'd', 'queue', ?, NULLIF(?, ''), ?, ?, 1)`,
			id, id, session, status, outcome, int64(epoch), generation)
	}
	admit("started", session, dead, "started", "", 1)
	admit("queued", session, dead, "queued", "", nil)
	admit("steering", session, dead, "terminal", authority.Steering, 1)
	admit("theirs", other, live, "started", "", 1)
	turn, admitted := workers.TurnPrefix+session+":0123456789abcdef", workers.AdmissionExecution("started")
	execute := func(id, session, kind string, epoch authority.Epoch, status string) {
		fencedExec(t, first, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
			VALUES (?, ?, ?, ?, 1, ?, 'digest')`, id, session, kind, int64(epoch), status)
	}
	execute(admitted, session, "compute", dead, "running")
	execute(turn, session, "compute", dead, "running")
	execute(turn+workers.ChildSeparator+"aa", session, "child", dead, "running")
	execute("cron-run", session, "cron", dead, "registered")
	execute("finished", session, "compute", dead, "terminal")
	execute("their-run", other, "compute", live, "running")
	receipt := func(execution string, sequence int, result string) {
		fencedExec(t, first, `INSERT INTO worker_receipts (execution_id, sequence, payload_digest, result_json) VALUES (?, ?, 'd', ?)`,
			execution, sequence, result)
	}
	receipt(turn, 1, `{"messages":[{"role":"user"}]}`)
	receipt(turn, 2, `{"count":1}`)
	receipt(turn+workers.ChildSeparator+"aa", 1, `{"session":{"id":"x"}}`)
	receipt(admitted, 1, `{"messages":[]}`)
	for _, held := range [][2]string{{"a", gone + ":compress"}, {"b", kept + ":compress"}} {
		fencedExec(t, first, `INSERT INTO compression_locks (session_id, holder, acquired_at, expires_at) VALUES (?, ?, 1, 9e9)`, held[0], held[1])
		fencedExec(t, first, `INSERT INTO session_turn_leases (conversation_id, holder, acquired_at, expires_at) VALUES (?, ?, 1, 9e9)`, held[0], held[1])
	}
	delegate := func(id, state, owner, claim string, attempts int) {
		fencedExec(t, first, `INSERT INTO async_delegations (delegation_id, profile, origin_session, state, dispatched_at, updated_at,
			delivery_attempts, owner, delivery_claim, delivery_claimed_at) VALUES (?, 'default', 'origin', ?, 1, 1, ?, ?, NULLIF(?, ''), 1)`,
			id, state, attempts, owner, claim)
	}
	delegate("claimed", "completed", gone, gone+":claim", 2)
	delegate("spent", "completed", gone, gone+":claim", authority.DelegationMaxDeliveries)
	delegate("theirs", "completed", kept, kept+":claim", 2)
	delegate("running", "running", gone, "", 0)
	fencedExec(t, first, `INSERT INTO resumable_subagents (subagent_id, profile, state, owner, record_json, created_at, updated_at)
		VALUES ('child', 'default', 'running', ?, '{}', 1, 1)`, gone)
	if err := firstSelf.Close(); err != nil {
		t.Fatal(err)
	}

	begunEpoch(t, second, "second")
	staleEpoch(t, fenceIn(t, first, dead), "the late write from the ended process")
	epochIs(t, first, 0)
	if err := fenceIn(t, third, live); err != nil {
		t.Fatalf("takeover fenced out live process: %v", err)
	}
	expect := func(what, query, want string, args ...any) {
		t.Helper()
		if got := fencedText(t, second, query, args...); got != want {
			t.Errorf("%s is %q, want %q", what, got, want)
		}
	}
	expect("retired dead epoch", `SELECT retired_at IS NOT NULL FROM runtime_epochs WHERE epoch = ?`, "1", int64(dead))
	for id, want := range map[string]string{"started": "unknown", "queued": "queued", "steering": "terminal", "theirs": "started"} {
		expect("the admission "+id, `SELECT status FROM admissions WHERE admission_id = ?`, want, id)
	}
	expect("interrupted input", `SELECT outcome || ':' || (settled_at IS NOT NULL) FROM admissions WHERE admission_id = 'steering'`,
		"interrupted:1")
	for id, want := range map[string]string{admitted: "unknown", turn: "terminal", turn + workers.ChildSeparator + "aa": "terminal",
		"cron-run": "unknown", "finished": "terminal", "their-run": "running"} {
		expect("execution "+id, `SELECT status FROM worker_executions WHERE execution_id = ?`, want, id)
	}
	expect("retired turn read receipt", `SELECT result_json FROM worker_receipts WHERE execution_id = ? AND sequence = 1`, retiredReceipt, turn)
	expect("preserved turn mutation receipt", `SELECT result_json FROM worker_receipts WHERE execution_id = ? AND sequence = 2`, `{"count":1}`, turn)
	expect("retired child read receipt", `SELECT result_json FROM worker_receipts WHERE execution_id = ?`, retiredReceipt,
		turn+workers.ChildSeparator+"aa")
	expect("unknown execution receipt", `SELECT result_json FROM worker_receipts WHERE execution_id = ?`, `{"messages":[]}`, admitted)
	for _, table := range []string{"compression_locks", "session_turn_leases"} {
		expect(table+" holders", `SELECT group_concat(holder) FROM `+table, kept+":compress")
	}
	expect("released delivery claim", `SELECT delivery_state || ':' || COALESCE(delivery_claim, '') FROM async_delegations WHERE delegation_id = 'claimed'`,
		"pending:")
	expect("capped delivery claim", `SELECT delivery_state || ':' || COALESCE(delivery_claim, '') FROM async_delegations WHERE delegation_id = 'spent'`,
		"dropped:")
	expect("live delivery claim", `SELECT delivery_claim FROM async_delegations WHERE delegation_id = 'theirs'`, kept+":claim")
	expect("running delegation unit", `SELECT state FROM async_delegations WHERE delegation_id = 'running'`, "running")
	expect("running subagent", `SELECT state FROM resumable_subagents WHERE subagent_id = 'child'`, "running")
	expect("dead process session owner", `SELECT owner FROM sessions WHERE id = ?`, "", session)
	expect("live process session owner", `SELECT owner FROM sessions WHERE id = ?`, kept, other)
}

// Releasing a dead session owner during check also retires its epoch cleanly.
func TestReleaseTakesOverTheEpochOfADeadOwner(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	first, firstSelf := openTestStore(t, dir)
	second, _ := openTestStore(t, dir)
	dead := begunEpoch(t, first, "first")
	session, err := first.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Own(ctx, session.GetId()); err != nil {
		t.Fatal(err)
	}
	if err := firstSelf.Close(); err != nil {
		t.Fatal(err)
	}
	if err := second.Own(ctx, session.GetId()); err != nil {
		t.Fatalf("Own() after the owner ended: %v", err)
	}
	staleEpoch(t, fenceIn(t, first, dead), "the late write from the released owner")
	if owner := fencedText(t, second, `SELECT owner FROM sessions WHERE id = ?`, session.GetId()); owner != second.self() {
		t.Fatalf("session owner after Own = %q", owner)
	}
	epochIs(t, second, 0)
}

// takeOverEnded ignores live epochs, retires dead processes' epochs, and becomes a no-op on repeat runs.
func TestTakeOverEndedLeavesLiveEpochs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first, firstSelf := openTestStore(t, dir)
	second, _ := openTestStore(t, dir)
	epoch := begunEpoch(t, first, "first")
	if err := second.takeOverEnded(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := fenceIn(t, first, epoch); err != nil {
		t.Fatalf("takeOverEnded retired live epoch: %v", err)
	}
	if err := firstSelf.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := second.takeOverEnded(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	staleEpoch(t, fenceIn(t, first, epoch), "the late write after the housekeeping takeover")
}

// Epoch numbers are never reused across processes or after pruning retired epoch rows.
func TestEpochNumbersNeverRepeat(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first, _ := openTestStore(t, dir)
	second, _ := openTestStore(t, dir)
	given := []authority.Epoch{begunEpoch(t, first, "a"), begunEpoch(t, second, "b"), begunEpoch(t, first, "c")}
	fencedExec(t, first, `DELETE FROM runtime_epochs WHERE retired_at IS NOT NULL`)
	given = append(given, begunEpoch(t, second, "d"))
	fencedExec(t, first, `DELETE FROM runtime_epochs`)
	given = append(given, begunEpoch(t, first, "e"), begunEpoch(t, second, "f"))
	if !slices.IsSorted(given) || len(slices.Compact(slices.Clone(given))) != len(given) {
		t.Fatalf("epochs = %v, expected strictly monotonic sequence", given)
	}
	epochIs(t, first, given[4])
	epochIs(t, second, given[5])
}
