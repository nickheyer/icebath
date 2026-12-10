package sessions

import (
	"encoding/json"
	"math"
	"regexp"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
)

// The secrets the reservation cases mint, and the principal that sends their inputs, which ledgerInsert stores
const (
	reservedSecret    = "wwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwwww"
	childSecret       = "child-secret-0000000000000001"
	reservedPrincipal = authority.Principal("local:p")
)

// childHex is the form of a child execution id of exec-1: the parent id, the separator and 16 hex digits
var childHex = regexp.MustCompile(`^exec-1/child:[0-9a-f]{16}$`)

// startedInput inserts an input to the session that the epoch started at the generation, sent by reservedPrincipal, and moves the
// session to that generation, as the claim of the input does
func startedInput(t *testing.T, st *store, id, session string, epoch authority.Epoch, generation int64) {
	t.Helper()
	ledgerInsert(t, st, id, session, "[]", "started", "", int64(epoch), generation)
	fencedExec(t, st, `UPDATE sessions SET runtime_generation = ? WHERE id = ?`, generation, session)
}

// reserveOf returns the reservation of the input under the epoch for reservedPrincipal, with the verified identity of a process
func reserveOf(epoch authority.Epoch, admission string) workers.Reserve {
	return workers.Reserve{Epoch: epoch, Admission: admission, Principal: reservedPrincipal, Profile: "profile-a", PID: 4242,
		Birth: 1700000000.5, Secret: reservedSecret}
}

// scopeClaim returns the claim the execution of the scope proves itself with for the principal, and fails the test when it has none
func scopeClaim(t *testing.T, scope workers.Scope, principal authority.Principal) string {
	t.Helper()
	claim, err := scope.Claim(principal)
	if err != nil {
		t.Fatal(err)
	}
	return claim
}

// finishAt ends the execution with execution.finish at the place and fails the test when the finish fails
func finishAt(t *testing.T, st *store, at workers.Ident) {
	t.Helper()
	if _, err := st.receipt(t.Context(), at, workers.OpFinish, json.RawMessage(`{}`),
		map[string]operation{workers.OpFinish: finishExecution}); err != nil {
		t.Fatalf("execution.finish of %s: %v", at.Execution, err)
	}
}

// The claim check is one read that answers the record of a registered execution, refuses a missing execution, then another session,
// then another generation and then a secret that does not prove it, checks the text of the secret only once the execution matched, and
// answers for a terminal execution too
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
		t.Fatalf("the registration again = %+v, %v", again, err)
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
		refusedWith(t, err, c.reason, "the claim check of "+c.execution+" on "+c.session)
	}
	if after := admRevision(t, st, session); after != revision {
		t.Errorf("the claim checks moved the revision from %d to %d", revision, after)
	}
	finishAt(t, st, workers.Ident{Epoch: epoch, Execution: "exec-1", Session: session, Sequence: 1})
	record, err := facet.VerifyClaim(ctx, "exec-1", session, 0, reservedSecret)
	if err != nil || record.Status != workers.StatusTerminal || record.Generation != 0 || record.Sequence != 1 {
		t.Errorf("the claim check of a finished execution = %+v, %v", record, err)
	}
}

// A reservation inserts a registered compute execution on the session of the input at its generation, answers the scope with the epoch,
// and keeps the digest of the claim over the scope and the principal, so only that claim proves the execution. The input stays started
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
		t.Fatalf("the scope is %+v, want %+v", scope, want)
	}
	record, err := facet.VerifyClaim(ctx, scope.Execution, scope.Session, scope.Generation, scopeClaim(t, scope, reservedPrincipal))
	if err != nil || record.Kind != workers.KindCompute || record.Status != workers.StatusRegistered || record.Epoch != epoch ||
		record.Sequence != 0 {
		t.Fatalf("the reserved execution is %+v, %v", record, err)
	}
	_, err = facet.VerifyClaim(ctx, scope.Execution, scope.Session, scope.Generation, scopeClaim(t, scope, "someone-else"))
	refusedWith(t, err, fault.ReasonPermissionDenied, "the claim for another principal")
	if status := fencedText(t, st, `SELECT status FROM admissions WHERE admission_id = 'adm-1'`); status != "started" {
		t.Errorf("the input is %s, want started", status)
	}
	if at, err := facet.ExecutionSession(ctx, scope.Execution); err != nil || at != session {
		t.Errorf("ExecutionSession() = %q, %v, want %q", at, err, session)
	}
}

// A reservation refuses a malformed secret, process id or start time before the store, then a stale epoch, a missing input, an input
// that is not the running turn of the epoch and another sender in that order, writing nothing, and a second reservation of the input
// conflicts instead of replaying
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
		"an empty secret":          func(r *workers.Reserve) { r.Secret = "" },
		"a process id of 0":        func(r *workers.Reserve) { r.PID = 0 },
		"a start time below 0":     func(r *workers.Reserve) { r.Birth = -1 },
		"a start time that is NaN": func(r *workers.Reserve) { r.Birth = math.NaN() },
		"an infinite start time":   func(r *workers.Reserve) { r.Birth = math.Inf(1) },
	} {
		reserve := stale
		edit(&reserve)
		_, err := facet.ReserveAdmission(ctx, reserve)
		refusedWith(t, err, fault.ReasonInvalidParams, what)
	}
	_, err := facet.ReserveAdmission(ctx, stale)
	refusedWith(t, err, fault.ReasonStaleEpoch, "a stale epoch")
	for reason, reserve := range map[string]workers.Reserve{
		fault.ReasonNotFound:           {Epoch: epoch, Admission: "absent", Principal: "someone-else", PID: 1, Secret: reservedSecret},
		fault.ReasonProducerNotStarted: {Epoch: epoch, Admission: "adm-queued", Principal: "someone-else", PID: 1, Secret: reservedSecret},
		fault.ReasonPermissionDenied:   {Epoch: epoch, Admission: "adm-1", Principal: "someone-else", PID: 1, Secret: reservedSecret},
	} {
		_, err := facet.ReserveAdmission(ctx, reserve)
		refusedWith(t, err, reason, "the reservation of "+reserve.Admission)
	}
	if at, err := facet.ExecutionSession(ctx, workers.AdmissionExecution("adm-1")); err != nil || at != "" {
		t.Fatalf("a refused reservation wrote the execution on %q, %v", at, err)
	}
	if _, err := facet.ReserveAdmission(ctx, reserveOf(epoch, "adm-1")); err != nil {
		t.Fatalf("ReserveAdmission() = %v", err)
	}
	_, err = facet.ReserveAdmission(ctx, reserveOf(epoch, "adm-1"))
	refusedWith(t, err, fault.ReasonAdmissionConflict, "the second reservation of the input")
}

// A live execution on the session of the input refuses the reservation, and so does an input that an earlier epoch of the process
// started, which the takeover of that epoch left unknown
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
	refusedWith(t, err, fault.ReasonStaleGeneration, "a reservation beside a live execution")
	other := authoritySession(t, st)
	startedInput(t, st, "adm-2", other, epoch, 1)
	next := begunEpoch(t, st, "restart")
	_, err = facet.ReserveAdmission(ctx, reserveOf(next, "adm-2"))
	refusedWith(t, err, fault.ReasonProducerNotStarted, "the input of an earlier epoch")
}

// The stored sender of the input belongs to the principal of the reservation under the owner rule: a sign-in stamp is the host owner's
// under the rule, never a stranger's, and without a rule only the same stamp belongs. The claim binds the subject when one is given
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
		refusedWith(t, err, fault.ReasonPermissionDenied, "the reservation for "+string(c.principal))
	}
	reserve := reserveOf(epoch, "adm-1")
	reserve.Principal, reserve.Owner, reserve.Subject = "uid:1000", rule, "subject-a"
	scope, err := facet.ReserveAdmission(ctx, reserve)
	if err != nil || scope.Session != session {
		t.Fatalf("the reservation for the owner = %+v, %v", scope, err)
	}
	if _, err := facet.VerifyClaim(ctx, scope.Execution, session, 1, scopeClaim(t, scope, "subject-a")); err != nil {
		t.Errorf("the claim for the subject: %v", err)
	}
	_, err = facet.VerifyClaim(ctx, scope.Execution, session, 1, scopeClaim(t, scope, "uid:1000"))
	refusedWith(t, err, fault.ReasonPermissionDenied, "the claim for the principal when a subject is given")
}

// The execution runs on the session the local conversation of the input routes to now: the session itself for a fresh binding, the
// continuation of a reset for a moved one, which takes the generation of the input and joins its lineage, and a receipt whose lineage does
// not validate refuses the reservation as storage_unavailable before an existing execution conflicts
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
		t.Fatalf("the reservation on a fresh binding = %+v, %v", scope, err)
	}
	if lineage := fencedText(t, st, `SELECT lineage_json FROM admissions WHERE admission_id = 'adm-1'`); lineage != "[]" {
		t.Errorf("the lineage of an input on its own session became %s", lineage)
	}
	moved := reservedLocal(t, st, epoch, localBinding("req-moved")).Session
	// A local /new moves the conversation: the reset ends the session and makes the continuation that names it, which the receipt targets
	next := "moved-child"
	if err := (bindings{st}).ResetTarget(ctx, epoch, moved, bindingEntry(next)); err != nil {
		t.Fatalf("ResetTarget(%s) = %v", moved, err)
	}
	startedInput(t, st, "adm-2", moved, epoch, 3)
	scope, err = facet.ReserveAdmission(ctx, reserveOf(epoch, "adm-2"))
	if err != nil || scope.Session != next || scope.Generation != 3 {
		t.Fatalf("the reservation on a moved binding = %+v, %v", scope, err)
	}
	if generation := fencedText(t, st, `SELECT runtime_generation FROM sessions WHERE id = ?`, next); generation != "3" {
		t.Errorf("the session the input runs on is at generation %s, want 3", generation)
	}
	if last := fencedText(t, st, `SELECT json_extract(lineage_json, '$[#-1]') FROM admissions WHERE admission_id = 'adm-2'`); last != next {
		t.Errorf("the lineage of the input ends at %s, want %s", last, next)
	}
	if at, err := facet.ExecutionSession(ctx, scope.Execution); err != nil || at != next {
		t.Errorf("the execution runs on %q, %v", at, err)
	}
	fencedExec(t, st, `UPDATE session_receipts SET lineage_json = '[]' WHERE session_id = ?`, bound)
	_, err = facet.ReserveAdmission(ctx, reserveOf(epoch, "adm-1"))
	refusedWith(t, err, fault.ReasonStorageUnavailable, "a reservation over a broken receipt")
}

// The loss of a reservation ends the execution, leaves the input unknown so it is never run again on its own, and moves the revision of
// its session once; a second loss is refused and never applied again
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
		t.Errorf("the lost input is %s, want unknown", status)
	}
	if after := admRevision(t, st, session); after != revision+1 {
		t.Errorf("the revision moved from %d to %d, want one step", revision, after)
	}
	record, err := facet.VerifyClaim(ctx, scope.Execution, session, 1, scopeClaim(t, scope, reservedPrincipal))
	if err != nil || record.Status != workers.StatusTerminal {
		t.Errorf("the lost execution is %+v, %v", record, err)
	}
	if live, err := facet.LiveWorker(ctx); err != nil || live {
		t.Errorf("LiveWorker() after the loss = %v, %v", live, err)
	}
	err = facet.LoseReservation(ctx, epoch, "adm-1", scope.Execution, 1)
	refusedWith(t, err, fault.ReasonStaleGeneration, "the second loss")
}

// The loss of a reservation refuses a stale epoch, a missing input, another generation, a missing execution and an execution that is not
// the reservation of the input, in that order, and writes nothing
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
		refusedWith(t, err, c.reason, "the loss of "+c.admission+" with "+c.execution)
	}
	if status := fencedText(t, st, `SELECT status FROM admissions WHERE admission_id = 'adm-1'`); status != "started" {
		t.Errorf("a refused loss left the input %s", status)
	}
	record, err := facet.VerifyClaim(ctx, scope.Execution, session, 1, scopeClaim(t, scope, reservedPrincipal))
	if err != nil || record.Status != workers.StatusRegistered {
		t.Errorf("a refused loss left the execution %+v, %v", record, err)
	}
}

// childRig is a store with a parent session that has a working folder, a git branch and a repository root, a live epoch of this process,
// and exec-1 registered on the parent at generation 0
type childRig struct {
	t      *testing.T
	st     *store
	epoch  authority.Epoch
	parent string
}

// newChildRig opens the store and sets the rig up in it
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

// at returns the place of a write of exec-1 on the parent at the sequence
func (r *childRig) at(sequence int64) workers.Ident {
	return workers.Ident{Epoch: r.epoch, Execution: "exec-1", Session: r.parent, Sequence: sequence}
}

// claim returns the claim of a child with every owner-reserved fact set and the two limits
func (r *childRig) claim(children, depth int) workers.ChildClaim {
	return workers.ChildClaim{PID: 4242, Birth: 1700000000.5, Principal: "subject-a", Subagent: "sub-1", Transcript: "/t/sub-1.jsonl",
		Directory: "/w/sub", Provider: "prov-a", Account: "acct-1", Children: children, Depth: depth}
}

// reserve runs child.reserve at at with the payload text and the claim
func (r *childRig) reserve(at workers.Ident, payload string, claim workers.ChildClaim) (workers.ChildReservation, error) {
	return (executions{r.st}).ReserveChild(r.t.Context(), at, json.RawMessage(payload), claim)
}

// child runs child.reserve with the payload of the secret and fails the test unless it reserved a child
func (r *childRig) child(at workers.Ident, secret string, claim workers.ChildClaim) workers.Child {
	r.t.Helper()
	payload, err := authority.CanonicalObject(workers.ReservePayload(secret))
	if err != nil {
		r.t.Fatal(err)
	}
	reservation, err := r.reserve(at, payload, claim)
	if err != nil || reservation.Child == nil || reservation.Refused != "" {
		r.t.Fatalf("child.reserve at %d of %s = %+v, %v", at.Sequence, at.Execution, reservation, err)
	}
	return *reservation.Child
}

// refusal runs child.reserve with the payload of the secret and fails the test unless it answered the refusal code as its receipt
func (r *childRig) refusal(at workers.Ident, claim workers.ChildClaim, code string) {
	r.t.Helper()
	reservation, err := r.reserve(at, `{"secret":"`+childSecret+`"}`, claim)
	if err != nil || reservation.Child != nil || reservation.Refused != code {
		r.t.Fatalf("child.reserve at %d of %s = %+v, %v, want the code %s", at.Sequence, at.Execution, reservation, err, code)
	}
}

// A reservation mints a running child execution of the reserving execution at generation 0 and its subagent session, with the relation,
// the owner-reserved facts of the claim, the profile, folder, branch and repository root of the parent where the claim leaves them, and
// the marker of the parent in its model settings. Only the claim of its scope proves the child, an exact resend answers the same child,
// and another secret at the same place conflicts
func TestWorkerChildReservationMintsARunningChildAndItsSession(t *testing.T) {
	t.Parallel()
	r := newChildRig(t)
	ctx := t.Context()
	claim := r.claim(10, 1)
	child := r.child(r.at(1), childSecret, claim)
	if !childHex.MatchString(child.Execution) || child.Generation != 0 {
		t.Fatalf("the child is %+v", child)
	}
	row, err := r.st.Get(ctx, child.Session)
	if err != nil {
		t.Fatal(err)
	}
	if row.GetSource() != sessions.SourceSubagent || row.GetSurface() != sessions.SourceSubagent || row.GetRelation() != sessions.RelationSubagent ||
		row.GetParentId() != r.parent || row.GetProfile() != "default" || row.GetSubagentId() != "sub-1" ||
		row.GetTranscriptPath() != "/t/sub-1.jsonl" || row.GetDirectory() != "/w/sub" || row.GetProvider() != "prov-a" ||
		row.GetAccount() != "acct-1" || row.GetGitBranch() != "main" || row.GetGitRoot() != "/repo" || row.GetConversationId() != child.Session {
		t.Errorf("the subagent session is %v", row)
	}
	var config map[string]string
	if err := json.Unmarshal([]byte(row.GetModelConfig()), &config); err != nil || len(config) != 1 || config["_delegate_from"] != r.parent {
		t.Errorf("the model settings of the subagent are %s", row.GetModelConfig())
	}
	proof := scopeClaim(t, claim.Scope(child, childSecret), claim.Principal)
	record, err := (executions{r.st}).VerifyClaim(ctx, child.Execution, child.Session, 0, proof)
	if err != nil || record.Kind != workers.KindChild || record.Status != workers.StatusRunning || record.Epoch != r.epoch {
		t.Fatalf("the child execution is %+v, %v", record, err)
	}
	_, err = (executions{r.st}).VerifyClaim(ctx, child.Execution, child.Session, 0, scopeClaim(t, claim.Scope(child, childSecret), "subject-b"))
	refusedWith(t, err, fault.ReasonPermissionDenied, "the claim of the child for another principal")
	if again := r.child(r.at(1), childSecret, claim); again != child {
		t.Errorf("the resend answered %+v, want %+v", again, child)
	}
	_, err = r.reserve(r.at(1), `{"secret":"dddddddddddddddddddddddddddddddd"}`, claim)
	refusedWith(t, err, fault.ReasonAdmissionConflict, "another secret at the same place")
	if n := readCount(t, r.st, `SELECT COUNT(*) FROM worker_executions WHERE kind = 'child'`); n != 1 {
		t.Errorf("the store holds %d child executions, want 1", n)
	}
}

// The profile of the claim wins over the parent's, and a claim with no folder leaves the folder of the parent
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
		t.Errorf("the subagent session is in %q at %q, want coder at /parent", row.GetProfile(), row.GetDirectory())
	}
	proof := scopeClaim(t, claim.Scope(child, childSecret), claim.Principal)
	if _, err := (executions{r.st}).VerifyClaim(t.Context(), child.Execution, child.Session, 0, proof); err != nil {
		t.Errorf("the claim over the profile of the claim: %v", err)
	}
}

// The refusals of a reservation are committed receipts that move the stream on: the refusal of the caller first, then the capacity over
// the live direct children, then the depth of a child's own reservation. A finished child frees its place, and a grandchild is not a
// direct child of the reserving execution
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
		t.Errorf("the stream of exec-1 reached %s, want 4", last)
	}
	if n := readCount(t, r.st, `SELECT COUNT(*) FROM worker_executions WHERE kind = 'child'`); n != 2 {
		t.Fatalf("the store holds %d child executions, want 2", n)
	}
	finishAt(t, r.st, workers.Ident{Epoch: r.epoch, Execution: first.Execution, Session: first.Session, Sequence: 1})
	r.child(r.at(5), childSecret, r.claim(2, 1))
	r.child(workers.Ident{Epoch: r.epoch, Execution: second.Execution, Session: second.Session, Sequence: 2}, childSecret, r.claim(10, 2))
	r.child(r.at(6), childSecret, r.claim(3, 1))
}

// The receipt digest covers the secret alone: a resend with other limits and another refusal replays the child, and a payload whose text
// differs but decodes the same is the same request. The fences answer before the shape of the payload, and past them a payload with
// another key or a secret outside its bounds is invalid_params that leaves the place free
func TestWorkerChildReservationDigestsOnlyTheSecret(t *testing.T) {
	t.Parallel()
	r := newChildRig(t)
	first := r.child(r.at(1), childSecret, r.claim(10, 1))
	refuses := r.claim(0, 0)
	refuses.Refused = "runtime_draining"
	if again := r.child(r.at(1), childSecret, refuses); again != first {
		t.Errorf("the resend with other limits answered %+v, want %+v", again, first)
	}
	again, err := r.reserve(r.at(1), `{ "secret" : "`+childSecret+`" }`, r.claim(10, 1))
	if err != nil || again.Child == nil || *again.Child != first {
		t.Errorf("the resend of the same payload in other text = %+v, %v", again, err)
	}
	stale := workers.Ident{Epoch: r.epoch + 7, Execution: "exec-1", Session: r.parent, Sequence: 2}
	_, err = r.reserve(stale, `{"secret":"`+childSecret+`","extra":1}`, r.claim(10, 1))
	refusedWith(t, err, fault.ReasonStaleEpoch, "a malformed payload under a stale epoch")
	for _, payload := range []string{
		`{"secret":"short"}`, `{"secret":"` + strings.Repeat("x", workers.ChildSecretMax+1) + `"}`, `{"secret":7}`, `{"secret":null}`,
		`{"secret":"` + childSecret + `","extra":1}`, `{}`, `{"other":"` + childSecret + `"}`,
	} {
		_, err := r.reserve(r.at(2), payload, r.claim(10, 1))
		refusedWith(t, err, fault.ReasonInvalidParams, "the payload "+payload)
	}
	_, err = r.reserve(r.at(2), `["`+childSecret+`"]`, r.claim(10, 1))
	refusedWith(t, err, fault.ReasonInvalidParams, "a payload that is a list")
	if last := fencedText(t, r.st, `SELECT last_sequence FROM worker_executions WHERE execution_id = 'exec-1'`); last != "1" {
		t.Errorf("the refused payloads moved the stream to %s", last)
	}
	for _, secret := range []string{strings.Repeat("s", workers.ChildSecretMin), strings.Repeat("é", workers.ChildSecretMax)} {
		r.child(r.at(r.reached()+1), secret, r.claim(10, 1))
	}
}

// reached returns the place the receipts of exec-1 reached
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

// The reads of the execution ledger: the session of an execution, empty for an empty or unknown id, and whether any execution still runs
func TestWorkerExecutionReadsAnswerFromTheLedger(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	facet := executions{st}
	session := authoritySession(t, st)
	epoch := begunEpoch(t, st, "reads")
	if live, err := facet.LiveWorker(ctx); err != nil || live {
		t.Fatalf("LiveWorker() on an empty ledger = %v, %v", live, err)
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
		t.Fatalf("LiveWorker() with a registered execution = %v, %v", live, err)
	}
	finishAt(t, st, workers.Ident{Epoch: epoch, Execution: "exec-1", Session: session, Sequence: 1})
	if live, err := facet.LiveWorker(ctx); err != nil || live {
		t.Errorf("LiveWorker() once every execution ended = %v, %v", live, err)
	}
}
