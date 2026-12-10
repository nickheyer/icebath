package sessions

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// authoritySession creates a session in the store and returns its id
func authoritySession(t *testing.T, st *store) string {
	t.Helper()
	session, err := st.Create(t.Context(), &sessionsv1.Session{Profile: "default", Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	return session.GetId()
}

// ledgerInsert adds an admission row with the given status, outcome, owner epoch and generation, where nil stores NULL
func ledgerInsert(t *testing.T, st *store, id, session, lineage, status, outcome string, epoch, generation any) {
	t.Helper()
	fencedExec(t, st, `INSERT INTO admissions (admission_id, request_id, principal_id, session_id, lineage_json, payload_json, payload_digest,
		intent, status, outcome, owner_epoch, generation, created_at) VALUES (?, ?, 'local:p', ?, ?, '{"text":"hi"}', 'd', 'queue', ?,
		NULLIF(?, ''), ?, ?, 1)`, id, id, session, lineage, status, outcome, epoch, generation)
}

// authorityWrite runs fn inside one write of the store
func authorityWrite(t *testing.T, st *store, fn func(tx *sql.Tx) error) error {
	t.Helper()
	return st.write(t.Context(), fn)
}

// refusedWith fails the test unless err carries a refusal with the reason
func refusedWith(t *testing.T, err error, reason, what string) {
	t.Helper()
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != reason {
		t.Fatalf("%s: got %v, want the %s refusal", what, err, reason)
	}
}

// A plain refusal of a shared step takes its authority class with its field and detail, and every other error passes unchanged
func TestTypedGivesTheAuthorityClass(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{fault.ReasonStaleEpoch, fault.ReasonStaleGeneration, fault.ReasonRevisionConflict} {
		var stale *fault.Stale
		err := typed(fault.Refuse(reason, "field", "detail"), "s1")
		if !errors.As(err, &stale) || string(stale.Kind) != reason || stale.Field != "field" || stale.Detail != "detail" || !errors.Is(err, fault.ErrStale) {
			t.Fatalf("typed(%s) = %#v", reason, err)
		}
	}
	var unknown *fault.UnknownExecution
	if err := typed(fault.Refuse(fault.ReasonUnknownExecution, "", ""), "s1"); !errors.As(err, &unknown) || unknown.Entity != "session" ||
		unknown.ID != "s1" || !errors.Is(err, fault.ErrUnknownExecution) {
		t.Fatalf("typed(unknown_execution) = %#v", err)
	}
	var proof *fault.ProofRejected
	if err := typed(fault.Refuse(fault.ReasonPermissionDenied, "", ""), "s1"); !errors.As(err, &proof) || !errors.Is(err, fault.ErrProofRejected) {
		t.Fatalf("typed(permission_denied) = %#v", err)
	}
	busy := fault.Refuse(fault.ReasonSessionBusy, "", "")
	stale := &fault.Stale{Kind: fault.StaleEpoch}
	wrapped := fmt.Errorf("wrapped: %w", fault.Refuse(fault.ReasonStaleEpoch, "", ""))
	for _, err := range []error{busy, stale, wrapped, sql.ErrNoRows, nil} {
		if got := typed(err, "s1"); got != err {
			t.Fatalf("typed(%v) = %v, want it unchanged", err, got)
		}
	}
}

// A delivered transfer settles steered under a completed claim and interrupted under any other, a transfer that was not delivered
// returns to its place in the queue, and a transfer bound to another claim is left alone. A cancelled input and every settled transfer
// carry their settlement time, and a requeued one has none
func TestSteerTransfersSettleOrReturnToTheQueue(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	session := authoritySession(t, st)
	claim := authority.Fence{Epoch: 4, Generation: 2}
	for _, id := range []string{"delivered", "missed", "late", "elsewhere"} {
		generation := 2
		if id == "elsewhere" {
			generation = 3
		}
		ledgerInsert(t, st, id, session, "[]", "terminal", authority.Steering, 4, generation)
	}
	seq := fencedText(t, st, `SELECT seq FROM admissions WHERE admission_id = 'missed'`)
	err := authorityWrite(t, st, func(tx *sql.Tx) error {
		return settleSteerTransfers(t.Context(), tx, claim, map[string]bool{"delivered": true, "missed": false, "elsewhere": true},
			authority.OutcomeCompleted)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := authorityWrite(t, st, func(tx *sql.Tx) error {
		return settleSteerTransfers(t.Context(), tx, claim, map[string]bool{"late": true}, authority.OutcomeFailed)
	}); err != nil {
		t.Fatal(err)
	}
	row := `SELECT status || ':' || COALESCE(outcome, '') || ':' || COALESCE(generation, '') || ':' || (settled_at IS NOT NULL) || ':' || seq
		FROM admissions WHERE admission_id = ?`
	for id, want := range map[string]string{"delivered": "terminal:steered:2:1:", "missed": "queued:::0:" + seq,
		"late": "terminal:interrupted:2:1:", "elsewhere": "terminal:steering:3:0:"} {
		if got := fencedText(t, st, row, id); !strings.HasPrefix(got, want) {
			t.Errorf("the transfer %s reads %q, want it to start with %q", id, got, want)
		}
	}
	err = authorityWrite(t, st, func(tx *sql.Tx) error {
		moved, err := requeueTransfer(t.Context(), tx, "missed", claim)
		if moved {
			return errors.New("a queued input was requeued twice")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A replacement cancels the queued input it replaces and binds itself to it, its exact replay answers only while the binding names that
// input, and an input that left the queue or never existed is refused
func TestReplacedInputIsCancelledAndBound(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	session := authoritySession(t, st)
	ledgerInsert(t, st, "old", session, "[]", "queued", "", 1, nil)
	key, err := replacementKey("local:p", session, "req-2")
	if err != nil || !strings.HasPrefix(key, replacementPrefix) || len(key) != len(replacementPrefix)+64 {
		t.Fatalf("replacementKey = %q, %v", key, err)
	}
	if other, _ := replacementKey("local:q", session, "req-2"); other == key {
		t.Fatal("two senders share one replacement key")
	}
	if err := authorityWrite(t, st, func(tx *sql.Tx) error { return retireReplaced(t.Context(), tx, "old", key) }); err != nil {
		t.Fatal(err)
	}
	if got := fencedText(t, st, `SELECT status || ':' || outcome || ':' || (settled_at IS NOT NULL) FROM admissions WHERE admission_id = 'old'`); got !=
		"terminal:cancelled:1" {
		t.Fatalf("the replaced input reads %q", got)
	}
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	if err := checkReplaced(t.Context(), db, "old", key); err != nil {
		t.Fatalf("the replay of the replacement was refused: %v", err)
	}
	refusedWith(t, checkReplaced(t.Context(), db, "another", key), fault.ReasonAdmissionConflict, "a replay naming another input")
	refusedWith(t, checkReplaced(t.Context(), db, "old", replacementPrefix+"missing"), fault.ReasonAdmissionConflict, "a replay without a binding")
	refusedWith(t, authorityWrite(t, st, func(tx *sql.Tx) error { return retireReplaced(t.Context(), tx, "old", key) }), fault.ReasonAdmissionStarted,
		"replacing an input that left the queue")
	refusedWith(t, authorityWrite(t, st, func(tx *sql.Tx) error { return retireReplaced(t.Context(), tx, "missing", key) }), fault.ReasonNotFound,
		"replacing an input that never existed")
}

// The same change sent again gets its stored result, a change never committed gets none, and another change under the same request id
// is refused
func TestReplayReceiptAnswersTheSameChangeOnly(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	fencedExec(t, st, `INSERT INTO mutation_receipts (fingerprint, session_id, receipt_json, created_at) VALUES ('fp', 's', ?, 1)`,
		`{"digest":"d1","result":{"revision":2,"session_id":"s"}}`)
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	if result, found, err := replayReceipt(t.Context(), db, "unseen", "d1"); found || result != nil || err != nil {
		t.Fatalf("an unseen change replayed %s, %v, %v", result, found, err)
	}
	if result, found, err := replayReceipt(t.Context(), db, "fp", "d1"); !found || err != nil || string(result) != `{"revision":2,"session_id":"s"}` {
		t.Fatalf("the same change replayed %s, %v, %v", result, found, err)
	}
	_, _, err = replayReceipt(t.Context(), db, "fp", "d2")
	refusedWith(t, err, fault.ReasonAdmissionConflict, "another change under a spent request id")
}

// An execution answers only for its own session and for the generation both it and its session are at
func TestWorkerAssignmentChecksSessionAndGeneration(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	session, other := authoritySession(t, st), authoritySession(t, st)
	fencedExec(t, st, `UPDATE sessions SET runtime_generation = 3 WHERE id = ?`, session)
	fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
		VALUES ('run', ?, 'compute', 1, 3, 'running', 'secret-digest')`, session)
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	row, err := workerAssignment(t.Context(), db, "run", session, 3)
	if err != nil || row.Digest != "secret-digest" || row.Generation != 3 || row.Kind != "compute" {
		t.Fatalf("workerAssignment = %+v, %v", row, err)
	}
	_, err = workerAssignment(t.Context(), db, "missing", session, 3)
	refusedWith(t, err, fault.ReasonNotFound, "an execution that does not exist")
	if _, err := workerAssignment(t.Context(), db, "run", other, 3); !errors.Is(err, fault.ErrProofRejected) {
		t.Fatalf("an execution of another session answered: %v", err)
	}
	if _, err := workerAssignment(t.Context(), db, "run", session, 2); !errors.Is(err, fault.ErrStaleGeneration) {
		t.Fatalf("an earlier generation answered: %v", err)
	}
	done()
	fencedExec(t, st, `UPDATE sessions SET runtime_generation = 4 WHERE id = ?`, session)
	db, done, err = st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	var stale *fault.Stale
	if _, err := workerAssignment(t.Context(), db, "run", session, 3); !errors.As(err, &stale) || stale.Entity != "session" {
		t.Fatalf("a turn the session moved past answered: %v", err)
	}
	_, _, err = runtimeOf(t.Context(), db, "missing")
	refusedWith(t, err, fault.ReasonNotFound, "the runtime of a missing session")
}

// The input whose turn a claim runs is found on its own session and through its lineage, more than one is refused, and settling it ends
// the executions of its turn on both sessions with their read receipts retired, leaving another turn's execution alone
func TestAdmissionWorkersFollowTheLineage(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	logical, physical := authoritySession(t, st), authoritySession(t, st)
	claim := authority.Fence{Epoch: 5, Generation: 1}
	ledgerInsert(t, st, "turn", logical, `["`+logical+`","`+physical+`"]`, "started", "", 5, 1)
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, session := range []string{logical, physical} {
		row, err := linkedWorkerAdmission(t.Context(), db, session, claim, "started")
		if err != nil || row == nil || row.ID != "turn" {
			t.Fatalf("the input linked to %s is %+v, %v", session, row, err)
		}
	}
	if row, err := linkedWorkerAdmission(t.Context(), db, logical, claim, "queued"); row != nil || err != nil {
		t.Fatalf("a queued link found %+v, %v", row, err)
	}
	done()
	for _, run := range [][3]any{{"logical-run", logical, 1}, {"physical-run", physical, 1}, {"next-run", physical, 2}} {
		fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
			VALUES (?, ?, 'compute', 5, ?, 'running', 'd')`, run[0], run[1], run[2])
		fencedExec(t, st, `INSERT INTO worker_receipts (execution_id, sequence, payload_digest, result_json) VALUES (?, 1, 'd', '{"messages":[]}')`,
			run[0])
	}
	row, err := admissionRow(t.Context(), readDB(t, st), "turn")
	if err != nil {
		t.Fatal(err)
	}
	if err := authorityWrite(t, st, func(tx *sql.Tx) error { return retireAdmissionWorkers(t.Context(), tx, row, claim.Epoch) }); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"logical-run": "terminal" + retiredReceipt, "physical-run": "terminal" + retiredReceipt,
		"next-run": `running{"messages":[]}`} {
		got := fencedText(t, st, `SELECT e.status || r.result_json FROM worker_executions e JOIN worker_receipts r USING (execution_id)
			WHERE e.execution_id = ?`, id)
		if got != want {
			t.Errorf("the execution %s reads %q, want %q", id, got, want)
		}
	}
	ledgerInsert(t, st, "twin", physical, "[]", "started", "", 5, 1)
	_, err = linkedWorkerAdmission(t.Context(), readDB(t, st), physical, claim, "started")
	refusedWith(t, err, fault.ReasonAdmissionConflict, "two inputs owning one turn")
}

// readDB returns the database of the store for a read in a test, and releases the read when the test ends
func readDB(t *testing.T, s *store) *sql.DB {
	t.Helper()
	db, done, err := s.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(done)
	return db
}

// An input sent to a deleted session is answered from the retired copy of the same sender and request id, also when the client stamp
// differs, and refused when the delete kept none or kept another payload. A live session answers nil, and a stale epoch is refused. The
// admission row read falls back from the live row to the retired copy
func TestRetryRetiredAnswersFromTheRetiredCopy(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "retry")
	in := authority.Input{Epoch: epoch, Principal: "api:key", Session: "gone", Request: "req-1",
		Payload: map[string]any{"text": "hello", authority.SurfaceKey: map[string]any{authority.ClientKey: "app-1"}}}
	_, digest, err := in.Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := st.retryRetired(t.Context(), in); got != nil || err != nil {
		t.Fatalf("a live session answered %+v, %v", got, err)
	}
	fencedExec(t, st, `INSERT INTO retired_sessions (session_id, retired_at) VALUES ('gone', 50)`)
	fencedExec(t, st, `INSERT INTO retired_admissions (admission_id, seq, request_id, principal_id, session_id, payload_digest, intent, outcome,
		owner_epoch, generation, result_json, retired_at) VALUES ('kept', 7, 'req-1', 'api:key', 'gone', ?, 'queue', 'completed', 1, 2, '{}', 60)`,
		digest)
	restamped := in
	restamped.Payload = map[string]any{"text": "hello", authority.SurfaceKey: map[string]any{authority.ClientKey: "app-2"}}
	for _, sent := range []authority.Input{in, restamped} {
		got, err := st.retryRetired(t.Context(), sent)
		if err != nil || got == nil || got.ID != "kept" || got.Seq != 7 || got.Status != authority.AdmissionTerminal ||
			got.Outcome != authority.OutcomeCompleted || got.Retired.IsZero() || !got.Created.IsZero() || got.Payload == nil || got.Payload.Len() != 0 {
			t.Fatalf("the retry answered %+v, %v", got, err)
		}
	}
	changed := in
	changed.Payload = map[string]any{"text": "bye"}
	if _, err := st.retryRetired(t.Context(), changed); !errors.Is(err, authority.AdmittedConflict()) {
		t.Fatalf("another payload answered %v", err)
	}
	unknown := in
	unknown.Request = "req-9"
	_, err = st.retryRetired(t.Context(), unknown)
	refusedWith(t, err, fault.ReasonNotFound, "a request id the delete kept nothing for")
	stale := in
	stale.Epoch = epoch + 1
	_, err = st.retryRetired(t.Context(), stale)
	staleEpoch(t, err, "a retry under an epoch this process does not hold")
	bad := in
	bad.Request = ""
	_, err = st.retryRetired(t.Context(), bad)
	refusedWith(t, err, fault.ReasonInvalidParams, "an empty request id")
	session := authoritySession(t, st)
	ledgerInsert(t, st, "live", session, "[]", "queued", "", 1, nil)
	db := readDB(t, st)
	if row, err := admissionRow(t.Context(), db, "live"); err != nil || row.Status != "queued" || row.Retired != 0 {
		t.Fatalf("the live row reads %+v, %v", row, err)
	}
	if row, err := admissionRow(t.Context(), db, "kept"); err != nil || row.Status != "terminal" || row.Payload != "{}" || row.Retired != 60 {
		t.Fatalf("the retired copy reads %+v, %v", row, err)
	}
	_, err = admissionRow(t.Context(), db, "missing")
	refusedWith(t, err, fault.ReasonNotFound, "an admission that never existed")
}

// A row whose stored intent or status is outside the words the ledger writes is refused where it becomes a record, as upstream's record
// refuses it
func TestLedgerRowRefusesWordsOutsideTheLedger(t *testing.T) {
	t.Parallel()
	for _, r := range []ledgerRow{{Payload: "{}", Intent: "later", Status: "queued"}, {Payload: "{}", Intent: "queue", Status: "finished"}} {
		_, err := r.admission()
		refusedWith(t, err, fault.ReasonStorageUnavailable, "the row "+r.Intent+" "+r.Status)
	}
	if _, err := (ledgerRow{Payload: "{}", Intent: "queue", Status: "terminal"}).admission(); err != nil {
		t.Fatalf("a row in the ledger's words was refused: %v", err)
	}
}
