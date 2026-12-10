package sessions

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
)

// A turn of an admitted input starts in one write: the input runs at the next generation of the session, and its execution of the kind
// asked runs at that generation under the epoch, proven by the claim of its scope. A claim whose head moved reserves nothing, and a
// reservation the store refuses leaves the input queued and the generation where it was
func TestClaimTurnClaimsReservesAndAdoptsInOneWrite(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	l, facet := ledger{st}, executions{st}
	epoch := begunEpoch(t, st, "turns")
	session := authoritySession(t, st)
	first := admAdmit(t, l, admInput(epoch, session, "req-1", "first"), true)
	second := admAdmit(t, l, admInput(epoch, session, "req-2", "second"), true)
	if claimed, moved, scope, err := facet.ClaimTurn(ctx, reserveOf(epoch, second.ID), session, workers.KindCron, nil); claimed != nil ||
		!moved || scope != (workers.Scope{}) || err != nil {
		t.Fatalf("a claim behind another input = %+v, %v, %+v, %v", claimed, moved, scope, err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM worker_executions`); n != 0 {
		t.Fatalf("a claim that claimed nothing left %d executions", n)
	}
	claimed, moved, scope, err := facet.ClaimTurn(ctx, reserveOf(epoch, first.ID), session, workers.KindCron, nil)
	if err != nil || claimed == nil || moved || claimed.ID != first.ID || claimed.Generation != 1 {
		t.Fatalf("ClaimTurn() = %+v, %v, %v", claimed, moved, err)
	}
	if scope.Execution != workers.AdmissionExecution(first.ID) || scope.Session != session || scope.Generation != 1 || scope.Epoch != epoch {
		t.Fatalf("the scope is %+v", scope)
	}
	if got := fencedText(t, st, `SELECT kind || ':' || status || ':' || generation FROM worker_executions WHERE execution_id = ?`,
		scope.Execution); got != "cron:running:1" {
		t.Fatalf("the execution is %s", got)
	}
	if owner := admNumber(t, st, `SELECT owner_epoch FROM worker_executions WHERE execution_id = ?`, scope.Execution); owner != int64(epoch) {
		t.Fatalf("the execution runs under the epoch %d", owner)
	}
	if record, err := facet.VerifyClaim(ctx, scope.Execution, session, 1, scopeClaim(t, scope, reservedPrincipal)); err != nil ||
		record.Status != workers.StatusRunning {
		t.Fatalf("the claim of the scope proves %+v, %v", record, err)
	}
	admSettle(t, l, claimed)
	// A reservation for another sender is refused, and the claim goes back with it
	other := reserveOf(epoch, second.ID)
	other.Principal = "local:q"
	_, _, _, err = facet.ClaimTurn(ctx, other, session, workers.KindCompute, nil)
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonPermissionDenied {
		t.Fatalf("a reservation for another sender = %v", err)
	}
	if status := admStatus(t, st, second.ID); status != "queued:" {
		t.Fatalf("the input of a refused reservation is %s", status)
	}
	if generation := admNumber(t, st, `SELECT runtime_generation FROM sessions WHERE id = ?`, session); generation != 1 {
		t.Fatalf("a refused reservation moved the generation to %d", generation)
	}
	_, _, _, err = facet.ClaimTurn(ctx, reserveOf(epoch, second.ID), session, workers.Kind("batch"), nil)
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams {
		t.Fatalf("an unknown kind = %v", err)
	}
}

// A turn no admission holds moves the generation of its session by one and registers its execution there in one write, refuses while
// another turn of the conversation runs, and runs past a turn cut short
func TestStartTurnMovesTheGenerationAndRegisters(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	l, facet := ledger{st}, executions{st}
	epoch := begunEpoch(t, st, "turns")
	session := authoritySession(t, st)
	execution := workers.TurnExecution(session)
	record, err := facet.StartTurn(ctx, epoch, execution, session, workers.KindCompute, reservedSecret)
	if err != nil || record.Execution != execution || record.Generation != 1 || record.Status != workers.StatusRegistered ||
		record.Kind != workers.KindCompute || record.Epoch != epoch {
		t.Fatalf("StartTurn() = %+v, %v", record, err)
	}
	if generation := admNumber(t, st, `SELECT runtime_generation FROM sessions WHERE id = ?`, session); generation != 1 {
		t.Fatalf("the generation is %d", generation)
	}
	if _, err := facet.VerifyClaim(ctx, execution, session, 1, reservedSecret); err != nil {
		t.Fatalf("the secret does not prove the turn: %v", err)
	}
	_, err = facet.StartTurn(ctx, epoch, workers.TurnExecution(session), session, workers.KindCompute, reservedSecret)
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonSessionBusy {
		t.Fatalf("a second turn while one runs = %v", err)
	}
	if _, err := facet.StartTurn(ctx, epoch, execution, session, workers.KindCompute, reservedSecret); err == nil {
		t.Fatal("a turn took an execution id another turn holds")
	}
	finishAt(t, st, workers.Ident{Epoch: epoch, Execution: execution, Session: session, Generation: 1, Sequence: 1})
	// A turn cut short does not hold back a turn the process issues itself
	row := admAdmit(t, l, admInput(epoch, session, "req-1", "cut short"), true)
	cut := admClaim(t, l, epoch, session, row.ID)
	if _, err := l.MarkUnknown(ctx, cut.Fence(), cut.ID, nil); err != nil {
		t.Fatal(err)
	}
	next, err := facet.StartTurn(ctx, epoch, workers.TurnExecution(session), session, workers.KindCron, reservedSecret)
	if err != nil || next.Generation != 3 || next.Kind != workers.KindCron {
		t.Fatalf("a turn past a turn cut short = %+v, %v", next, err)
	}
	_, err = facet.StartTurn(ctx, epoch, workers.TurnExecution("missing"), "missing", workers.KindCompute, reservedSecret)
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonNotFound {
		t.Fatalf("a missing session = %v", err)
	}
}
