package sessions

import (
	"encoding/json"
	"math"
	"regexp"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
)

// Test fixture secrets and owner principal stored by ledgerInsert.
const (
	reservedSecret    = "wwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwww"
	childSecret       = "child-secret-0000000000000001"
	reservedPrincipal = authority.Principal("local:p")
)

// childHex matches generated child execution IDs under exec-1.
var childHex = regexp.MustCompile(`^exec-1/child:[0-9a-f]{16}$`)

// startedInput inserts a started admission at epoch and generation and syncs session runtime_generation.
func startedInput(t *testing.T, st *store, id, session string, epoch authority.Epoch, generation int64) {
	t.Helper()
	ledgerInsert(t, st, id, session, "[]", "started", "", int64(epoch), generation)
	fencedExec(t, st, `UPDATE sessions SET runtime_generation = ? WHERE id = ?`, generation, session)
}

// reserveOf builds a Reserve request under epoch for reservedPrincipal.
func reserveOf(epoch authority.Epoch, admission string) workers.Reserve {
	return workers.Reserve{Epoch: epoch, Admission: admission, Principal: reservedPrincipal, Profile: "profile-a", PID: 4242,
		Birth: 1700000000.5, Secret: reservedSecret}
}

// scopeClaim derives the claimant proof string for principal under scope.
func scopeClaim(t *testing.T, scope workers.Scope, principal authority.Principal) string {
	t.Helper()
	claim, err := scope.Claim(principal)
	if err != nil {
		t.Fatal(err)
	}
	return claim
}

// finishAt executes execution.finish at at.
func finishAt(t *testing.T, st *store, at workers.Ident) {
	t.Helper()
	if _, err := st.receipt(t.Context(), at, workers.OpFinish, json.RawMessage(`{}`),
		map[string]operation{workers.OpFinish: finishExecution}); err != nil {
		t.Fatalf("execution.finish for %s: %v", at.Execution, err)
	}
}

// VerifyClaim validates missing execution, mismatched session, mismatched generation, wrong secret,
// malformed secret syntax (after match), leaves runtime_revision untouched, and accepts terminal executions.
func TestWorkerClaimCheckAnswersInItsOrder(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	facet := executions{st}
	session, other := authoritySession(t, st), authoritySession(t, st)
	epoch := begunEpoch(t, st, "claims")
	registered, err := facet.Register(ctx, epoch, "exec-1", session, 0, workers.KindCompute, reservedSecret, false)
	if err != nil {
		t.Fatal(err)
	}
	revision := admRevision(t, st, session)
	if record, err := facet.VerifyClaim(ctx, "exec-1", session, 0, reservedSecret); err != nil || record != registered {
		t.Fatalf("VerifyClaim() = %+v, %v, want %+v", record, err, registered)
	}
	if again, err := facet.Register(ctx, epoch, "exec-1", session, 0, workers.KindCompute, reservedSecret, false); err != nil || again != registered {
		t.Fatalf("idempotent Register() = %+v, %v", again, err)
	}
	wrong := "wrong-secret-0123456789abcd"
	for _, c := range []struct {
		reason, execution, session, secret string
		generation                         authority.Generation
	}{
		{fault.ReasonNotFound, "exec-absent", other, reservedSecret, 0},
		{fault.ReasonPermissionDenied, "exec-1", other, wrong, 9},
		{fault.ReasonStaleGeneration, "exec-1", session, wrong, 9},
		{fault.ReasonPermissionDenied, "exec-1", session, wrong, 0},
		{fault.ReasonInvalidParams, "exec-1", session, "", 0},
		{fault.ReasonInvalidParams, "exec-1", session, strings.Repeat("x", authority.IdentityMax+1), 0},
		{fault.ReasonNotFound, "", session, "", 0},
	} {
		_, err := facet.VerifyClaim(ctx, c.execution, c.session, c.generation, c.secret)
		refusedWith(t, err, c.reason, "VerifyClaim for "+c.execution+" on "+c.session)
	}
	if after := admRevision(t, st, session); after != revision {
		t.Errorf("VerifyClaim changed runtime_revision from %d to %d", revision, after)
	}
	finishAt(t, st, workers.Ident{Epoch: epoch, Execution: "exec-1", Session: session, Sequence: 1})
	record, err := facet.VerifyClaim(ctx, "exec-1", session, 0, reservedSecret)
	if err != nil || record.Status != workers.StatusTerminal || record.Generation != 0 || record.Sequence != 1 {
		t.Errorf("VerifyClaim on terminal execution = %+v, %v", record, err)
	}
}

// ReserveAdmission inserts a registered compute execution bound to the scope and principal while leaving admission started.
func TestWorkerReservationInsertsARegisteredComputeExecution(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	facet := executions{st}
	session := authoritySession(t, st)
	epoch := begunEpoch(t, st, "reserve")
	startedInput(t, st, "adm-1", session, epoch, 1)
	scope, err := facet.ReserveAdmission(ctx, reserveOf(epoch, "adm-1"))
	if err != nil {
		t.Fatalf("ReserveAdmission() = %v", err)
	}
	want := workers.Scope{Profile: "profile-a", Session: session, Execution: "admission-worker:adm-1", Generation: 1, PID: 4242,
		Birth: 1700000000.5, Secret: reservedSecret, Epoch: epoch}
	if scope != want {
		t.Fatalf("got scope %+v, want %+v", scope, want)
	}
	record, err := facet.VerifyClaim(ctx, scope.Execution, scope.Session, scope.Generation, scopeClaim(t, scope, reservedPrincipal))
	if err != nil || record.Kind != workers.KindCompute || record.Status != workers.StatusRegistered || record.Epoch != epoch ||
		record.Sequence != 0 {
		t.Fatalf("unexpected reserved execution: %+v, %v", record, err)
	}
	_, err = facet.VerifyClaim(ctx, scope.Execution, scope.Session, scope.Generation, scopeClaim(t, scope, "someone-else"))
	refusedWith(t, err, fault.ReasonPermissionDenied, "claim for another principal")
	if status := fencedText(t, st, `SELECT status FROM admissions WHERE admission_id = 'adm-1'`); status != "started" {
		t.Errorf("admission status = %s, want started", status)
	}
	if at, err := facet.ExecutionSession(ctx, scope.Execution); err != nil || at != session {
		t.Errorf("ExecutionSession() = %q, %v, want %q", at, err, session)
	}
}

// ReserveAdmission validates parameters, then epoch, admission existence/state, and principal ownership without writes on failure;
// duplicate reservations fail with admission_conflict.
func TestWorkerReservationRefusesInItsOrderAndWritesNothing(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	facet := executions{st}
	session := authoritySession(t, st)
	epoch := begunEpoch(t, st, "reserve")
	startedInput(t, st, "adm-1", session, epoch, 1)
	ledgerInsert(t, st, "adm-queued", session, "[]", "queued", "", nil, nil)
	stale := reserveOf(epoch+7, "absent")
	for what, edit := range map[string]func(*workers.Reserve){
		"empty secret":   func(r *workers.Reserve) { r.Secret = "" },
		"zero PID":       func(r *workers.Reserve) { r.PID = 0 },
		"negative birth": func(r *workers.Reserve) { r.Birth = -1 },
		"NaN birth":      func(r *workers.Reserve) { r.Birth = math.NaN() },
		"infinite birth": func(r *workers.Reserve) { r.Birth = math.Inf(1) },
	} {
		reserve := stale
		edit(&reserve)
		_, err := facet.ReserveAdmission(ctx, reserve)
		refusedWith(t, err, fault.ReasonInvalidParams, what)
	}
	_, err := facet.ReserveAdmission(ctx, stale)
	refusedWith(t, err, fault.ReasonStaleEpoch, "stale epoch")
	for reason, reserve := range map[string]workers.Reserve{
		fault.ReasonNotFound:           {Epoch: epoch, Admission: "absent", Principal: "someone-else", PID: 1, Secret: reservedSecret},
		fault.ReasonProducerNotStarted: {Epoch: epoch, Admission: "adm-queued", Principal: "someone-else", PID: 1, Secret: reservedSecret},
		fault.ReasonPermissionDenied:   {Epoch: epoch, Admission: "adm-1", Principal: "someone-else", PID: 1, Secret: reservedSecret},
	} {
		_, err := facet.ReserveAdmission(ctx, reserve)
		refusedWith(t, err, reason, "reservation of "+reserve.Admission)
	}
	if at, err := facet.ExecutionSession(ctx, workers.AdmissionExecution("adm-1")); err != nil || at != "" {
		t.Fatalf("refused reservation wrote execution on %q, %v", at, err)
	}
	if _, err := facet.ReserveAdmission(ctx, reserveOf(epoch, "adm-1")); err != nil {
		t.Fatalf("ReserveAdmission() = %v", err)
	}
	_, err = facet.ReserveAdmission(ctx, reserveOf(epoch, "adm-1"))
	refusedWith(t, err, fault.ReasonAdmissionConflict, "duplicate reservation")
}

// ReserveAdmission rejects concurrent live executions and inputs started in a prior superseded epoch.
func TestWorkerReservationRefusesLiveWorkAndAnotherEpoch(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	facet := executions{st}
	session := authoritySession(t, st)
	epoch := begunEpoch(t, st, "reserve")
	startedInput(t, st, "adm-1", session, epoch, 1)
	if _, err := facet.Register(ctx, epoch, "exec-live", session, 1, workers.KindCompute, reservedSecret, false); err != nil {
		t.Fatal(err)
	}
	_, err := facet.ReserveAdmission(ctx, reserveOf(epoch, "adm-1"))
	refusedWith(t, err, fault.ReasonStaleGeneration, "reservation alongside live execution")
	other := authoritySession(t, st)
	startedInput(t, st, "adm-2", other, epoch, 1)
	next := begunEpoch(t, st, "restart")
	_, err = facet.ReserveAdmission(ctx, reserveOf(next, "adm-2"))
	refusedWith(t, err, fault.ReasonProducerNotStarted, "input from prior epoch")
}

// Principal matching evaluates the OwnerRule policy and binds the Subject override when specified.
func TestWorkerReservationReadsTheSenderThroughTheOwnerRule(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	facet := executions{st}
	session := authoritySession(t, st)
	epoch := begunEpoch(t, st, "owner")
	startedInput(t, st, "adm-1", session, epoch, 1)
	fencedExec(t, st, `UPDATE admissions SET principal_id = 'basic:admin' WHERE admission_id = 'adm-1'`)
	rule := &authority.OwnerRule{HostSubject: "uid:1000", LoginProviders: map[string]bool{"basic": true}}
	for _, c := range []struct {
		principal authority.Principal
		rule      *authority.OwnerRule
	}{{"uid:2000", rule}, {"uid:1000", nil}} {
		reserve := reserveOf(epoch, "adm-1")
		reserve.Principal, reserve.Owner = c.principal, c.rule
		_, err := facet.ReserveAdmission(ctx, reserve)
		refusedWith(t, err, fault.ReasonPermissionDenied, "reservation for "+string(c.principal))
	}
	reserve := reserveOf(epoch, "adm-1")
	reserve.Principal, reserve.Owner, reserve.Subject = "uid:1000", rule, "subject-a"
	scope, err := facet.ReserveAdmission(ctx, reserve)
	if err != nil || scope.Session != session {
		t.Fatalf("owner reservation = %+v, %v", scope, err)
	}
	if _, err := facet.VerifyClaim(ctx, scope.Execution, session, 1, scopeClaim(t, scope, "subject-a")); err != nil {
		t.Errorf("subject claim failed: %v", err)
	}
	_, err = facet.VerifyClaim(ctx, scope.Execution, session, 1, scopeClaim(t, scope, "uid:1000"))
	refusedWith(t, err, fault.ReasonPermissionDenied, "principal claim when subject is set")
}

// Reserved executions route to the binding's current physical target session and record invalid receipt lineages as storage_unavailable.
func TestWorkerReservationRunsOnThePhysicalTarget(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	facet := executions{st}
	epoch := begunEpoch(t, st, "bound")
	bound := reservedLocal(t, st, epoch, localBinding("req-bound")).Session
	startedInput(t, st, "adm-1", bound, epoch, 1)
	scope, err := facet.ReserveAdmission(ctx, reserveOf(epoch, "adm-1"))
	if err != nil || scope.Session != bound {
		t.Fatalf("fresh binding reservation = %+v, %v", scope, err)
	}
	if lineage := fencedText(t, st, `SELECT lineage_json FROM admissions WHERE admission_id = 'adm-1'`); lineage != "[]" {
		t.Errorf("unexpected lineage for direct session: %s", lineage)
	}
	moved := reservedLocal(t, st, epoch, localBinding("req-moved")).Session
	// A local reset routes subsequent work to the continuation session recorded in the receipt.
	next := "moved-child"
	if err := (bindings{st}).ResetTarget(ctx, epoch, moved, bindingEntry(next)); err != nil {
		t.Fatalf("ResetTarget(%s) = %v", moved, err)
	}
	startedInput(t, st, "adm-2", moved, epoch, 3)
	scope, err = facet.ReserveAdmission(ctx, reserveOf(epoch, "adm-2"))
	if err != nil || scope.Session != next || scope.Generation != 3 {
		t.Fatalf("moved binding reservation = %+v, %v", scope, err)
	}
	if generation := fencedText(t, st, `SELECT runtime_generation FROM sessions WHERE id = ?`, next); generation != "3" {
		t.Errorf("target session runtime_generation = %s, want 3", generation)
	}
	if last := fencedText(t, st, `SELECT json_extract(lineage_json, '$[#-1]') FROM admissions WHERE admission_id = 'adm-2'`); last != next {
		t.Errorf("admission lineage tail = %s, want %s", last, next)
	}
	if at, err := facet.ExecutionSession(ctx, scope.Execution); err != nil || at != next {
		t.Errorf("ExecutionSession() = %q, %v, want %q", at, err, next)
	}
	fencedExec(t, st, `UPDATE session_receipts SET lineage_json = '[]' WHERE session_id = ?`, bound)
	_, err = facet.ReserveAdmission(ctx, reserveOf(epoch, "adm-1"))
	refusedWith(t, err, fault.ReasonStorageUnavailable, "reservation with invalid receipt lineage")
}

// LoseReservation terminates the execution, marks the admission unknown, bumps runtime_revision, and rejects repeat calls.
func TestWorkerLoseReservationEndsTheExecutionAndLeavesTheInputUnknown(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	facet := executions{st}
	session := authoritySession(t, st)
	epoch := begunEpoch(t, st, "lose")
	startedInput(t, st, "adm-1", session, epoch, 1)
	scope, err := facet.ReserveAdmission(ctx, reserveOf(epoch, "adm-1"))
	if err != nil {
		t.Fatal(err)
	}
	revision := admRevision(t, st, session)
	if err := facet.LoseReservation(ctx, epoch, "adm-1", scope.Execution, 1); err != nil {
		t.Fatalf("LoseReservation() = %v", err)
	}
	if status := fencedText(t, st, `SELECT status FROM admissions WHERE admission_id = 'adm-1'`); status != "unknown" {
		t.Errorf("admission status = %s, want unknown", status)
	}
	if after := admRevision(t, st, session); after != revision+1 {
		t.Errorf("runtime_revision = %d, want %d", after, revision+1)
	}
	record, err := facet.VerifyClaim(ctx, scope.Execution, session, 1, scopeClaim(t, scope, reservedPrincipal))
	if err != nil || record.Status != workers.StatusTerminal {
		t.Errorf("execution after loss = %+v, %v", record, err)
	}
	if live, err := facet.LiveWorker(ctx); err != nil || live {
		t.Errorf("LiveWorker() after loss = %v, %v", live, err)
	}
	err = facet.LoseReservation(ctx, epoch, "adm-1", scope.Execution, 1)
	refusedWith(t, err, fault.ReasonStaleGeneration, "duplicate loss")
}

// LoseReservation rejects stale epochs, missing admissions, wrong generations, missing executions, and mismatched executions without writes.
func TestWorkerLoseReservationRefusesInItsOrderAndWritesNothing(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	facet := executions{st}
	session, other := authoritySession(t, st), authoritySession(t, st)
	epoch := begunEpoch(t, st, "lose")
	startedInput(t, st, "adm-1", session, epoch, 1)
	scope, err := facet.ReserveAdmission(ctx, reserveOf(epoch, "adm-1"))
	if err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
		VALUES ('exec-other', ?, 'compute', ?, 1, 'registered', 'digest')`, other, int64(epoch))
	for _, c := range []struct {
		reason, admission, execution string
		epoch                        authority.Epoch
		generation                   authority.Generation
	}{
		{fault.ReasonStaleEpoch, "absent", scope.Execution, epoch + 7, 1},
		{fault.ReasonNotFound, "absent", scope.Execution, epoch, 1},
		{fault.ReasonStaleGeneration, "adm-1", scope.Execution, epoch, 2},
		{fault.ReasonStaleGeneration, "adm-1", "absent", epoch, 1},
		{fault.ReasonStaleGeneration, "adm-1", "exec-other", epoch, 1},
	} {
		err := facet.LoseReservation(ctx, c.epoch, c.admission, c.execution, c.generation)
		refusedWith(t, err, c.reason, "LoseReservation "+c.admission+" / "+c.execution)
	}
	if status := fencedText(t, st, `SELECT status FROM admissions WHERE admission_id = 'adm-1'`); status != "started" {
		t.Errorf("refused LoseReservation changed admission status to %s", status)
	}
	record, err := facet.VerifyClaim(ctx, scope.Execution, session, 1, scopeClaim(t, scope, reservedPrincipal))
	if err != nil || record.Status != workers.StatusRegistered {
		t.Errorf("refused LoseReservation changed execution to %+v, %v", record, err)
	}
}

// childRig sets up a parent session with cwd/git metadata, a live epoch, and a registered execution exec-1.
type childRig struct {
	t      *testing.T
	st     *store
	epoch  authority.Epoch
	parent string
}

// newChildRig initializes a childRig test fixture.
func newChildRig(t *testing.T) *childRig {
	t.Helper()
	st, _ := openTestStore(t, t.TempDir())
	r := &childRig{t: t, st: st, parent: authoritySession(t, st)}
	fencedExec(t, st, `UPDATE sessions SET cwd = '/parent', git_branch = 'main', git_repo_root = '/repo' WHERE id = ?`, r.parent)
	r.epoch = begunEpoch(t, st, "children")
	if _, err := (executions{st}).Register(t.Context(), r.epoch, "exec-1", r.parent, 0, workers.KindCompute, reservedSecret, false); err != nil {
		t.Fatal(err)
	}
	return r
}

// at returns an execution Ident for exec-1 at sequence.
func (r *childRig) at(sequence int64) workers.Ident {
	return workers.Ident{Epoch: r.epoch, Execution: "exec-1", Session: r.parent, Sequence: sequence}
}

// claim returns a ChildClaim populated with owner metadata and concurrency/depth limits.
func (r *childRig) claim(children, depth int) workers.ChildClaim {
	return workers.ChildClaim{PID: 4242, Birth: 1700000000.5, Principal: "subject-a", Subagent: "sub-1", Transcript: "/t/sub-1.jsonl",
		Directory: "/w/sub", Provider: "prov-a", Account: "acct-1", Children: children, Depth: depth}
}

// reserve invokes ReserveChild with payload and claim.
func (r *childRig) reserve(at workers.Ident, payload string, claim workers.ChildClaim) (workers.ChildReservation, error) {
	return (executions{r.st}).ReserveChild(r.t.Context(), at, json.RawMessage(payload), claim)
}

// child invokes child.reserve for secret and fails unless a Child is returned.
func (r *childRig) child(at workers.Ident, secret string, claim workers.ChildClaim) workers.Child {
	r.t.Helper()
	payload, err := authority.CanonicalObject(workers.ReservePayload(secret))
	if err != nil {
		r.t.Fatal(err)
	}
	reservation, err := r.reserve(at, payload, claim)
	if err != nil || reservation.Child == nil || reservation.Refused != "" {
		r.t.Fatalf("child.reserve at seq=%d on %s = %+v, %v", at.Sequence, at.Execution, reservation, err)
	}
	return *reservation.Child
}

// refusal invokes child.reserve and fails unless Refused equals code.
func (r *childRig) refusal(at workers.Ident, claim workers.ChildClaim, code string) {
	r.t.Helper()
	reservation, err := r.reserve(at, `{"secret":"`+childSecret+`"}`, claim)
	if err != nil || reservation.Child != nil || reservation.Refused != code {
		r.t.Fatalf("child.reserve at seq=%d on %s = %+v, %v, want code %s", at.Sequence, at.Execution, reservation, err, code)
	}
}

// ReserveChild creates a running child execution and subagent session inheriting parent metadata,
// supports exact idempotent retries, and rejects conflicting payloads at the same sequence.
func TestWorkerChildReservationMintsARunningChildAndItsSession(t *testing.T) {
	t.Parallel()
	r := newChildRig(t)
	ctx := t.Context()
	claim := r.claim(10, 1)
	child := r.child(r.at(1), childSecret, claim)
	if !childHex.MatchString(child.Execution) || child.Generation != 0 {
		t.Fatalf("unexpected child: %+v", child)
	}
	row, err := r.st.Get(ctx, child.Session)
	if err != nil {
		t.Fatal(err)
	}
	if row.GetSource() != sessions.SourceSubagent || row.GetSurface() != sessions.SourceSubagent || row.GetRelation() != sessions.RelationSubagent ||
		row.GetParentId() != r.parent || row.GetProfile() != "default" || row.GetSubagentId() != "sub-1" ||
		row.GetTranscriptPath() != "/t/sub-1.jsonl" || row.GetDirectory() != "/w/sub" || row.GetProvider() != "prov-a" ||
		row.GetAccount() != "acct-1" || row.GetGitBranch() != "main" || row.GetGitRoot() != "/repo" || row.GetConversationId() != child.Session {
		t.Errorf("unexpected subagent session: %v", row)
	}
	var config map[string]string
	if err := json.Unmarshal([]byte(row.GetModelConfig()), &config); err != nil || len(config) != 1 || config["_delegate_from"] != r.parent {
		t.Errorf("unexpected subagent model_config: %s", row.GetModelConfig())
	}
	proof := scopeClaim(t, claim.Scope(child, childSecret), claim.Principal)
	record, err := (executions{r.st}).VerifyClaim(ctx, child.Execution, child.Session, 0, proof)
	if err != nil || record.Kind != workers.KindChild || record.Status != workers.StatusRunning || record.Epoch != r.epoch {
		t.Fatalf("unexpected child execution: %+v, %v", record, err)
	}
	_, err = (executions{r.st}).VerifyClaim(ctx, child.Execution, child.Session, 0, scopeClaim(t, claim.Scope(child, childSecret), "subject-b"))
	refusedWith(t, err, fault.ReasonPermissionDenied, "child claim for wrong principal")
	if again := r.child(r.at(1), childSecret, claim); again != child {
		t.Errorf("idempotent retry = %+v, want %+v", again, child)
	}
	_, err = r.reserve(r.at(1), `{"secret":"dddddddddddddddddddddddddddddddd"}`, claim)
	refusedWith(t, err, fault.ReasonAdmissionConflict, "conflicting secret at same sequence")
	if n := readCount(t, r.st, `SELECT COUNT(*) FROM worker_executions WHERE kind = 'child'`); n != 1 {
		t.Errorf("child execution count = %d, want 1", n)
	}
}

// Explicit claim.Profile overrides parent profile, while an empty claim.Directory inherits parent directory.
func TestWorkerChildReservationTakesTheProfileOfTheClaim(t *testing.T) {
	t.Parallel()
	r := newChildRig(t)
	claim := r.claim(10, 1)
	claim.Profile, claim.Directory = "coder", ""
	child := r.child(r.at(1), childSecret, claim)
	row, err := r.st.Get(t.Context(), child.Session)
	if err != nil {
		t.Fatal(err)
	}
	if row.GetProfile() != "coder" || row.GetDirectory() != "/parent" {
		t.Errorf("subagent session = profile=%q dir=%q, want coder /parent", row.GetProfile(), row.GetDirectory())
	}
	proof := scopeClaim(t, claim.Scope(child, childSecret), claim.Principal)
	if _, err := (executions{r.st}).VerifyClaim(t.Context(), child.Execution, child.Session, 0, proof); err != nil {
		t.Errorf("claim verification failed: %v", err)
	}
}

// Child reservation policy refusals commit receipts advancing sequence, enforce direct-child capacity and nesting depth,
// and reclaim capacity when children finish.
func TestWorkerChildReservationRefusalsAreCommittedReceipts(t *testing.T) {
	t.Parallel()
	r := newChildRig(t)
	draining := r.claim(10, 1)
	draining.Refused = "runtime_draining"
	r.refusal(r.at(1), draining, "runtime_draining")
	first := r.child(r.at(2), childSecret, r.claim(1, 1))
	r.refusal(r.at(3), r.claim(1, 1), workers.RefusedCapacity)
	second := r.child(r.at(4), childSecret, r.claim(2, 1))
	nested := workers.Ident{Epoch: r.epoch, Execution: second.Execution, Session: second.Session, Sequence: 1}
	r.refusal(nested, r.claim(10, 1), workers.RefusedDepth)
	if last := fencedText(t, r.st, `SELECT last_sequence FROM worker_executions WHERE execution_id = 'exec-1'`); last != "4" {
		t.Errorf("exec-1 last_sequence = %s, want 4", last)
	}
	if n := readCount(t, r.st, `SELECT COUNT(*) FROM worker_executions WHERE kind = 'child'`); n != 2 {
		t.Fatalf("child execution count = %d, want 2", n)
	}
	finishAt(t, r.st, workers.Ident{Epoch: r.epoch, Execution: first.Execution, Session: first.Session, Sequence: 1})
	r.child(r.at(5), childSecret, r.claim(2, 1))
	r.child(workers.Ident{Epoch: r.epoch, Execution: second.Execution, Session: second.Session, Sequence: 2}, childSecret, r.claim(10, 2))
	r.child(r.at(6), childSecret, r.claim(3, 1))
}

// Receipt digest hashes only the canonical JSON secret field; fences run before payload validation,
// and invalid payloads fail with invalid_params without advancing sequence.
func TestWorkerChildReservationDigestsOnlyTheSecret(t *testing.T) {
	t.Parallel()
	r := newChildRig(t)
	first := r.child(r.at(1), childSecret, r.claim(10, 1))
	refuses := r.claim(0, 0)
	refuses.Refused = "runtime_draining"
	if again := r.child(r.at(1), childSecret, refuses); again != first {
		t.Errorf("retry with altered claim limits = %+v, want %+v", again, first)
	}
	again, err := r.reserve(r.at(1), `{ "secret" : "`+childSecret+`" }`, r.claim(10, 1))
	if err != nil || again.Child == nil || *again.Child != first {
		t.Errorf("retry with differently formatted JSON = %+v, %v", again, err)
	}
	stale := workers.Ident{Epoch: r.epoch + 7, Execution: "exec-1", Session: r.parent, Sequence: 2}
	_, err = r.reserve(stale, `{"secret":"`+childSecret+`","extra":1}`, r.claim(10, 1))
	refusedWith(t, err, fault.ReasonStaleEpoch, "malformed payload with stale epoch")
	for _, payload := range []string{
		`{"secret":"short"}`, `{"secret":"` + strings.Repeat("x", workers.ChildSecretMax+1) + `"}`, `{"secret":7}`, `{"secret":null}`,
		`{"secret":"` + childSecret + `","extra":1}`, `{}`, `{"other":"` + childSecret + `"}`,
	} {
		_, err := r.reserve(r.at(2), payload, r.claim(10, 1))
		refusedWith(t, err, fault.ReasonInvalidParams, "payload "+payload)
	}
	_, err = r.reserve(r.at(2), `["`+childSecret+`"]`, r.claim(10, 1))
	refusedWith(t, err, fault.ReasonInvalidParams, "array payload")
	if last := fencedText(t, r.st, `SELECT last_sequence FROM worker_executions WHERE execution_id = 'exec-1'`); last != "1" {
		t.Errorf("rejected payloads advanced last_sequence to %s", last)
	}
	for _, secret := range []string{strings.Repeat("s", workers.ChildSecretMin), strings.Repeat("é", workers.ChildSecretMax)} {
		r.child(r.at(r.reached()+1), secret, r.claim(10, 1))
	}
}

// reached returns the last_sequence recorded for exec-1.
func (r *childRig) reached() int64 {
	r.t.Helper()
	var n int64
	db, done, err := r.st.read(r.t.Context())
	if err != nil {
		r.t.Fatal(err)
	}
	defer done()
	if err := db.QueryRowContext(r.t.Context(), `SELECT last_sequence FROM worker_executions WHERE execution_id = 'exec-1'`).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

// ExecutionSession returns the owning session (or "" for empty/missing IDs), and LiveWorker tracks non-terminal executions.
func TestWorkerExecutionReadsAnswerFromTheLedger(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	facet := executions{st}
	session := authoritySession(t, st)
	epoch := begunEpoch(t, st, "reads")
	if live, err := facet.LiveWorker(ctx); err != nil || live {
		t.Fatalf("LiveWorker() on empty store = %v, %v", live, err)
	}
	if _, err := facet.Register(ctx, epoch, "exec-1", session, 0, workers.KindCompute, reservedSecret, false); err != nil {
		t.Fatal(err)
	}
	for execution, want := range map[string]string{"": "", "exec-absent": "", "exec-1": session} {
		if at, err := facet.ExecutionSession(ctx, execution); err != nil || at != want {
			t.Errorf("ExecutionSession(%q) = %q, %v, want %q", execution, at, err, want)
		}
	}
	if live, err := facet.LiveWorker(ctx); err != nil || !live {
		t.Fatalf("LiveWorker() with registered execution = %v, %v", live, err)
	}
	finishAt(t, st, workers.Ident{Epoch: epoch, Execution: "exec-1", Session: session, Sequence: 1})
	if live, err := facet.LiveWorker(ctx); err != nil || live {
		t.Errorf("LiveWorker() after finish = %v, %v", live, err)
	}
}
