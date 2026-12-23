package sessions

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// authoritySession creates a session in the store and returns its ID.
func authoritySession(t *testing.T, st *store) string {
	t.Helper()
	session, err := st.Create(t.Context(), &sessionsv1.Session{Profile: "default", Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	return session.GetId()
}

// ledgerInsert inserts an admission row with the given fields (nil stores NULL).
func ledgerInsert(t *testing.T, st *store, id, session, lineage, status, outcome string, epoch, generation any) {
	t.Helper()
	fencedExec(t, st, `INSERT INTO admissions (admission_id, request_id, principal_id, session_id, lineage_json, payload_json, payload_digest,
		intent, status, outcome, owner_epoch, generation, created_at) VALUES (?, ?, 'local:p', ?, ?, '{"text":"hi"}', 'd', 'queue', ?,
		NULLIF(?, ''), ?, ?, 1)`, id, id, session, lineage, status, outcome, epoch, generation)
}

// authorityWrite runs fn inside a single store write transaction.
func authorityWrite(t *testing.T, st *store, fn func(tx *sql.Tx) error) error {
	t.Helper()
	return st.write(t.Context(), fn)
}

// refusedWith fails unless err carries a refusal with reason.
func refusedWith(t *testing.T, err error, reason, what string) {
	t.Helper()
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != reason {
		t.Fatalf("%s: got %v, want %s refusal", what, err, reason)
	}
}

// typed converts raw authority refusals to typed errors and leaves other errors unchanged.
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
			t.Fatalf("typed(%v) = %v, want unchanged", err, got)
		}
	}
}

// Delivered steering transfers settle as steered on completion or interrupted otherwise; undelivered transfers
// requeue at their original seq, and transfers bound to other claims are untouched.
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
			t.Errorf("transfer %s = %q, want prefix %q", id, got, want)
		}
	}
	err = authorityWrite(t, st, func(tx *sql.Tx) error {
		moved, err := requeueTransfer(t.Context(), tx, "missed", claim)
		if moved {
			return errors.New("queued admission was requeued twice")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Replacement cancels the replaced queued admission and binds to it; replay succeeds only when the binding matches,
// and non-queued or missing targets fail.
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
		t.Fatal("different principals share a replacement key")
	}
	if err := authorityWrite(t, st, func(tx *sql.Tx) error { return retireReplaced(t.Context(), tx, "old", key) }); err != nil {
		t.Fatal(err)
	}
	if got := fencedText(t, st, `SELECT status || ':' || outcome || ':' || (settled_at IS NOT NULL) FROM admissions WHERE admission_id = 'old'`); got !=
		"terminal:cancelled:1" {
		t.Fatalf("replaced admission = %q", got)
	}
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	if err := checkReplaced(t.Context(), db, "old", key); err != nil {
		t.Fatalf("checkReplaced refused replay: %v", err)
	}
	refusedWith(t, checkReplaced(t.Context(), db, "another", key), fault.ReasonAdmissionConflict, "replay matching wrong admission")
	refusedWith(t, checkReplaced(t.Context(), db, "old", replacementPrefix+"missing"), fault.ReasonAdmissionConflict, "replay without binding")
	refusedWith(t, authorityWrite(t, st, func(tx *sql.Tx) error { return retireReplaced(t.Context(), tx, "old", key) }), fault.ReasonAdmissionStarted,
		"replacing non-queued admission")
	refusedWith(t, authorityWrite(t, st, func(tx *sql.Tx) error { return retireReplaced(t.Context(), tx, "missing", key) }), fault.ReasonNotFound,
		"replacing missing admission")
}

// replayReceipt returns stored results for identical mutations, nil/false for unseen fingerprints,
// and admission_conflict when a request ID is reused with a different digest.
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
		t.Fatalf("unseen replay = %s, %v, %v", result, found, err)
	}
	if result, found, err := replayReceipt(t.Context(), db, "fp", "d1"); !found || err != nil || string(result) != `{"revision":2,"session_id":"s"}` {
		t.Fatalf("matching replay = %s, %v, %v", result, found, err)
	}
	_, _, err = replayReceipt(t.Context(), db, "fp", "d2")
	refusedWith(t, err, fault.ReasonAdmissionConflict, "request ID reused for different mutation")
}

// workerAssignment validates execution existence, owning session, and matching turn generation.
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
	refusedWith(t, err, fault.ReasonNotFound, "missing execution")
	if _, err := workerAssignment(t.Context(), db, "run", other, 3); !errors.Is(err, fault.ErrProofRejected) {
		t.Fatalf("wrong-session execution returned: %v", err)
	}
	if _, err := workerAssignment(t.Context(), db, "run", session, 2); !errors.Is(err, fault.ErrStaleGeneration) {
		t.Fatalf("stale execution generation returned: %v", err)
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
		t.Fatalf("advanced session returned: %v", err)
	}
	_, _, err = runtimeOf(t.Context(), db, "missing")
	refusedWith(t, err, fault.ReasonNotFound, "missing session runtime")
}

// linkedWorkerAdmission follows lineage, rejects multiple matching admissions for one turn, and retireAdmissionWorkers
// closes executions across lineage sessions while leaving other generations untouched.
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
			t.Fatalf("linked admission for %s = %+v, %v", session, row, err)
		}
	}
	if row, err := linkedWorkerAdmission(t.Context(), db, logical, claim, "queued"); row != nil || err != nil {
		t.Fatalf("unexpected queued link = %+v, %v", row, err)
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
			t.Errorf("execution %s = %q, want %q", id, got, want)
		}
	}
	ledgerInsert(t, st, "twin", physical, "[]", "started", "", 5, 1)
	_, err = linkedWorkerAdmission(t.Context(), readDB(t, st), physical, claim, "started")
	refusedWith(t, err, fault.ReasonAdmissionConflict, "multiple admissions for one turn")
}

// readDB opens a read connection and registers cleanup to release it.
func readDB(t *testing.T, s *store) *sql.DB {
	t.Helper()
	db, done, err := s.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(done)
	return db
}

// retryRetired returns retired tombstones for matching principal/request IDs (ignoring client stamps), refuses missing
// or mismatched entries, returns nil for live sessions, and checks epoch ownership; admissionRow falls back to tombstones.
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
		t.Fatalf("live session retryRetired = %+v, %v", got, err)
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
			t.Fatalf("retryRetired = %+v, %v", got, err)
		}
	}
	changed := in
	changed.Payload = map[string]any{"text": "bye"}
	if _, err := st.retryRetired(t.Context(), changed); !errors.Is(err, authority.AdmittedConflict()) {
		t.Fatalf("mismatched payload returned %v", err)
	}
	unknown := in
	unknown.Request = "req-9"
	_, err = st.retryRetired(t.Context(), unknown)
	refusedWith(t, err, fault.ReasonNotFound, "missing retired request ID")
	stale := in
	stale.Epoch = epoch + 1
	_, err = st.retryRetired(t.Context(), stale)
	staleEpoch(t, err, "stale epoch retry")
	bad := in
	bad.Request = ""
	_, err = st.retryRetired(t.Context(), bad)
	refusedWith(t, err, fault.ReasonInvalidParams, "empty request ID")
	session := authoritySession(t, st)
	ledgerInsert(t, st, "live", session, "[]", "queued", "", 1, nil)
	db := readDB(t, st)
	if row, err := admissionRow(t.Context(), db, "live"); err != nil || row.Status != "queued" || row.Retired != 0 {
		t.Fatalf("live admissionRow = %+v, %v", row, err)
	}
	if row, err := admissionRow(t.Context(), db, "kept"); err != nil || row.Status != "terminal" || row.Payload != "{}" || row.Retired != 60 {
		t.Fatalf("retired admissionRow = %+v, %v", row, err)
	}
	_, err = admissionRow(t.Context(), db, "missing")
	refusedWith(t, err, fault.ReasonNotFound, "missing admission")
}

// Rows with unrecognized intents or statuses are rejected with storage_unavailable during record conversion.
func TestLedgerRowRefusesWordsOutsideTheLedger(t *testing.T) {
	t.Parallel()
	for _, r := range []ledgerRow{{Payload: "{}", Intent: "later", Status: "queued"}, {Payload: "{}", Intent: "queue", Status: "finished"}} {
		_, err := r.admission()
		refusedWith(t, err, fault.ReasonStorageUnavailable, "row "+r.Intent+" "+r.Status)
	}
	if _, err := (ledgerRow{Payload: "{}", Intent: "queue", Status: "terminal"}).admission(); err != nil {
		t.Fatalf("valid ledgerRow rejected: %v", err)
	}
}
