package sessions

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// fencedExec runs the statement in one write of the store and fails the test when it fails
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

// fencedText returns the one value the query reads as text, empty for NULL, and fails the test when the read fails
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

// fenceIn runs the epoch fence of the store inside one of its writes
func fenceIn(t *testing.T, st *store, epoch authority.Epoch) error {
	t.Helper()
	return st.write(t.Context(), func(tx *sql.Tx) error { return st.fence(t.Context(), tx, epoch) })
}

// staleEpoch fails the test unless err is the stale_epoch refusal of the fence
func staleEpoch(t *testing.T, err error, what string) {
	t.Helper()
	var stale *fault.Stale
	if !errors.As(err, &stale) || stale.Kind != fault.StaleEpoch || !errors.Is(err, fault.ErrStaleEpoch) {
		t.Fatalf("%s: got %v, want the stale_epoch refusal", what, err)
	}
}

// begunEpoch begins an epoch for the store and fails the test when the begin fails
func begunEpoch(t *testing.T, st *store, instance string) authority.Epoch {
	t.Helper()
	epoch, err := epochs{st}.BeginEpoch(t.Context(), instance)
	if err != nil {
		t.Fatalf("BeginEpoch(%q): %v", instance, err)
	}
	return epoch
}

// epochIs fails the test unless the live epoch of the store is want, where 0 means none
func epochIs(t *testing.T, st *store, want authority.Epoch) {
	t.Helper()
	epoch, ok, err := epochs{st}.CurrentEpoch(t.Context())
	if err != nil || ok != (want != 0) || epoch != want {
		t.Fatalf("CurrentEpoch() = %d, %v, %v, want %d", epoch, ok, err, want)
	}
}

// A store numbers epochs from 1 and reads back the newest, refuses an instance that is not an identity text before it reads anything,
// refuses a process without a key, and declares the Fences capability. The fence passes only the live epoch of this process
func TestBeginEpochNumbersFromOneAndCurrentEpochReadsIt(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	if !st.Capabilities().Fences {
		t.Fatal("the store with the epoch fence does not declare Fences")
	}
	epochIs(t, st, 0)
	first, second := begunEpoch(t, st, "instance-a"), begunEpoch(t, st, "instance-b")
	if first != 1 || second != 2 {
		t.Fatalf("the first two epochs are %d and %d, want 1 and 2", first, second)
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
		t.Fatalf("the fence refused the live epoch: %v", err)
	}
	staleEpoch(t, fenceIn(t, st, second), "the fence on a retired epoch")
	for _, never := range []authority.Epoch{0, -1, widest + 1} {
		staleEpoch(t, fenceIn(t, st, never), "the fence on epoch "+never.String())
	}
	keyless := epochs{&store{registry: &sessions.Registry{}}}
	if _, err := keyless.BeginEpoch(t.Context(), "instance"); !errors.Is(err, sessions.ErrNoProcess) {
		t.Fatalf("a process without a key began an epoch: %v", err)
	}
	if epoch, ok, err := keyless.CurrentEpoch(t.Context()); ok || epoch != 0 || err != nil {
		t.Fatalf("a process without a key reads epoch %d, %v, %v", epoch, ok, err)
	}
}

// A begin commits one write, the first one and one that takes over the earlier epoch of this process alike, and a begin that fails after
// it retired the earlier epoch leaves that epoch live and in the fence (upstream test_begin_epoch_is_one_write,
// test_real_sqlite_full_aborts_admission_and_epoch_failure_is_atomic)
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
		t.Fatal("a begin whose epoch the store refused succeeded")
	}
	epochIs(t, st, epoch)
	if err := fenceIn(t, st, epoch); err != nil {
		t.Fatalf("a failed begin retired the live epoch: %v", err)
	}
	fencedExec(t, st, `DROP TRIGGER epoch_begin_refused`)
	if next := begunEpoch(t, st, "after"); next <= epoch {
		t.Fatalf("the begin after the failed one gave %d, not above %d", next, epoch)
	}
}

// Epochs belong to one store file, so a store in another settings folder has none
func TestEpochsAreScopeLocal(t *testing.T) {
	t.Parallel()
	here, _ := openTestStore(t, t.TempDir())
	there, _ := openTestStore(t, t.TempDir())
	begunEpoch(t, here, "here")
	epochIs(t, there, 0)
}

// Another live process that begins an epoch leaves this process's epoch valid, its sessions owned and its started turn running, and an
// epoch of one process never passes the fence of another. When this process begins again, its earlier epoch is retired and the turn of
// that epoch becomes unknown, while its sessions stay its own and the other process keeps its epoch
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
		t.Fatalf("the epoch %d of another process is not above %d", theirs, mine)
	}
	if err := fenceIn(t, first, mine); err != nil {
		t.Fatalf("another process's begin fenced this process out: %v", err)
	}
	if err := fenceIn(t, second, theirs); err != nil {
		t.Fatalf("the begin left its own process outside the fence: %v", err)
	}
	staleEpoch(t, fenceIn(t, first, theirs), "this process writing with the epoch of another")
	staleEpoch(t, fenceIn(t, second, mine), "another process writing with the epoch of this one")
	if status := fencedText(t, first, `SELECT status FROM admissions WHERE admission_id = 'turn'`); status != "started" {
		t.Fatalf("another process's begin left the running turn %s", status)
	}
	if owner := fencedText(t, first, `SELECT owner FROM sessions WHERE id = ?`, session.GetId()); owner != first.self() {
		t.Fatalf("another process's begin moved the session to %q", owner)
	}
	again := begunEpoch(t, first, "first again")
	if again <= theirs {
		t.Fatalf("the next epoch %d is not above %d", again, theirs)
	}
	staleEpoch(t, fenceIn(t, first, mine), "a write with the earlier epoch of this process")
	if err := fenceIn(t, second, theirs); err != nil {
		t.Fatalf("this process beginning again fenced the other out: %v", err)
	}
	epochIs(t, first, again)
	epochIs(t, second, theirs)
	if status := fencedText(t, first, `SELECT status FROM admissions WHERE admission_id = 'turn'`); status != "unknown" {
		t.Fatalf("the turn of the earlier epoch is %s, want unknown", status)
	}
	if owner := fencedText(t, first, `SELECT owner FROM sessions WHERE id = ?`, session.GetId()); owner != first.self() {
		t.Fatalf("beginning again released the session of this process to %q", owner)
	}
}

// When a process that ended is taken over by another process's begin, every late write with its epoch is stale_epoch, and the takeover
// settles what the epoch left: its started turn becomes unknown and its queued input waits, a passed input settles interrupted, a child
// and a turn the process issued itself end with their read receipts retired, every other live execution becomes unknown, its locks and
// leases go, its delivery claims are released or dropped at the cap, and its sessions are released. The work of a third live process,
// the running delegation unit and subagent of the dead process, and its delivery obligations stay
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
	staleEpoch(t, fenceIn(t, first, dead), "the late write of the process that ended")
	epochIs(t, first, 0)
	if err := fenceIn(t, third, live); err != nil {
		t.Fatalf("the takeover fenced out a live process: %v", err)
	}
	expect := func(what, query, want string, args ...any) {
		t.Helper()
		if got := fencedText(t, second, query, args...); got != want {
			t.Errorf("%s is %q, want %q", what, got, want)
		}
	}
	expect("the retirement of the dead epoch", `SELECT retired_at IS NOT NULL FROM runtime_epochs WHERE epoch = ?`, "1", int64(dead))
	for id, want := range map[string]string{"started": "unknown", "queued": "queued", "steering": "terminal", "theirs": "started"} {
		expect("the admission "+id, `SELECT status FROM admissions WHERE admission_id = ?`, want, id)
	}
	expect("the passed input", `SELECT outcome || ':' || (settled_at IS NOT NULL) FROM admissions WHERE admission_id = 'steering'`,
		"interrupted:1")
	for id, want := range map[string]string{admitted: "unknown", turn: "terminal", turn + workers.ChildSeparator + "aa": "terminal",
		"cron-run": "unknown", "finished": "terminal", "their-run": "running"} {
		expect("the execution "+id, `SELECT status FROM worker_executions WHERE execution_id = ?`, want, id)
	}
	expect("the read receipt of the turn", `SELECT result_json FROM worker_receipts WHERE execution_id = ? AND sequence = 1`, retiredReceipt, turn)
	expect("the change receipt of the turn", `SELECT result_json FROM worker_receipts WHERE execution_id = ? AND sequence = 2`, `{"count":1}`, turn)
	expect("the read receipt of the child", `SELECT result_json FROM worker_receipts WHERE execution_id = ?`, retiredReceipt,
		turn+workers.ChildSeparator+"aa")
	expect("the receipt of the unknown execution", `SELECT result_json FROM worker_receipts WHERE execution_id = ?`, `{"messages":[]}`, admitted)
	for _, table := range []string{"compression_locks", "session_turn_leases"} {
		expect("the holders of "+table, `SELECT group_concat(holder) FROM `+table, kept+":compress")
	}
	expect("the released claim", `SELECT delivery_state || ':' || COALESCE(delivery_claim, '') FROM async_delegations WHERE delegation_id = 'claimed'`,
		"pending:")
	expect("the claim at the cap", `SELECT delivery_state || ':' || COALESCE(delivery_claim, '') FROM async_delegations WHERE delegation_id = 'spent'`,
		"dropped:")
	expect("the claim of the live process", `SELECT delivery_claim FROM async_delegations WHERE delegation_id = 'theirs'`, kept+":claim")
	expect("the running unit", `SELECT state FROM async_delegations WHERE delegation_id = 'running'`, "running")
	expect("the running subagent", `SELECT state FROM resumable_subagents WHERE subagent_id = 'child'`, "running")
	expect("the owner of the dead process's session", `SELECT owner FROM sessions WHERE id = ?`, "", session)
	expect("the owner of the live process's session", `SELECT owner FROM sessions WHERE id = ?`, kept, other)
}

// A dead owner met by check is released with its epoch, so its late write is stale_epoch even before another process begins an epoch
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
	staleEpoch(t, fenceIn(t, first, dead), "the late write of the released owner")
	if owner := fencedText(t, second, `SELECT owner FROM sessions WHERE id = ?`, session.GetId()); owner != second.self() {
		t.Fatalf("the session is owned by %q after Own", owner)
	}
	epochIs(t, second, 0)
}

// The housekeeping takeover writes nothing while every epoch holder runs, takes over the epoch of a process that ended, and finds nothing
// left the next time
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
		t.Fatalf("the housekeeping takeover retired a live epoch: %v", err)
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

// An epoch number is never given twice: numbers grow across processes and begins, also after the reaper deleted the retired epochs and
// after every row is gone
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
		t.Fatalf("the epochs given were %v, each one above the one before", given)
	}
	epochIs(t, first, given[4])
	epochIs(t, second, given[5])
}
