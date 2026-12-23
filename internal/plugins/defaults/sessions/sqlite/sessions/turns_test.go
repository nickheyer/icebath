package sessions

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
)

// ClaimTurn atomically claims, reserves, and adopts a queued admission, rolling back if reservation fails or the queue head moved.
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
		t.Fatalf("out-of-order ClaimTurn = %+v, %v, %+v, %v", claimed, moved, scope, err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM worker_executions`); n != 0 {
		t.Fatalf("no-op ClaimTurn created %d executions", n)
	}
	claimed, moved, scope, err := facet.ClaimTurn(ctx, reserveOf(epoch, first.ID), session, workers.KindCron, nil)
	if err != nil || claimed == nil || moved || claimed.ID != first.ID || claimed.Generation != 1 {
		t.Fatalf("ClaimTurn() = %+v, %v, %v", claimed, moved, err)
	}
	if scope.Execution != workers.AdmissionExecution(first.ID) || scope.Session != session || scope.Generation != 1 || scope.Epoch != epoch {
		t.Fatalf("scope = %+v", scope)
	}
	if got := fencedText(t, st, `SELECT kind || ':' || status || ':' || generation FROM worker_executions WHERE execution_id = ?`,
		scope.Execution); got != "cron:running:1" {
		t.Fatalf("execution = %s", got)
	}
	if owner := admNumber(t, st, `SELECT owner_epoch FROM worker_executions WHERE execution_id = ?`, scope.Execution); owner != int64(epoch) {
		t.Fatalf("owner_epoch = %d", owner)
	}
	if record, err := facet.VerifyClaim(ctx, scope.Execution, session, 1, scopeClaim(t, scope, reservedPrincipal)); err != nil ||
		record.Status != workers.StatusRunning {
		t.Fatalf("VerifyClaim = %+v, %v", record, err)
	}
	admSettle(t, l, claimed)
	// Reservation permission failure rolls back the claim as well.
	other := reserveOf(epoch, second.ID)
	other.Principal = "local:q"
	_, _, _, err = facet.ClaimTurn(ctx, other, session, workers.KindCompute, nil)
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonPermissionDenied {
		t.Fatalf("wrong principal ClaimTurn err = %v", err)
	}
	if status := admStatus(t, st, second.ID); status != "queued:" {
		t.Fatalf("admission status after failed reservation = %s", status)
	}
	if generation := admNumber(t, st, `SELECT runtime_generation FROM sessions WHERE id = ?`, session); generation != 1 {
		t.Fatalf("runtime_generation after failed reservation = %d, want 1", generation)
	}
	_, _, _, err = facet.ClaimTurn(ctx, reserveOf(epoch, second.ID), session, workers.Kind("batch"), nil)
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams {
		t.Fatalf("unknown kind ClaimTurn err = %v", err)
	}
}

// StartTurn increments runtime_generation and registers an execution, rejecting busy conversations while allowing turns after unknown ones.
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
		t.Fatalf("runtime_generation = %d", generation)
	}
	if _, err := facet.VerifyClaim(ctx, execution, session, 1, reservedSecret); err != nil {
		t.Fatalf("VerifyClaim failed: %v", err)
	}
	_, err = facet.StartTurn(ctx, epoch, workers.TurnExecution(session), session, workers.KindCompute, reservedSecret)
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonSessionBusy {
		t.Fatalf("concurrent StartTurn err = %v", err)
	}
	if _, err := facet.StartTurn(ctx, epoch, execution, session, workers.KindCompute, reservedSecret); err == nil {
		t.Fatal("duplicate execution_id succeeded")
	}
	finishAt(t, st, workers.Ident{Epoch: epoch, Execution: execution, Session: session, Generation: 1, Sequence: 1})
	// Interrupted (unknown) admissions do not block StartTurn.
	row := admAdmit(t, l, admInput(epoch, session, "req-1", "cut short"), true)
	cut := admClaim(t, l, epoch, session, row.ID)
	if _, err := l.MarkUnknown(ctx, cut.Fence(), cut.ID, nil); err != nil {
		t.Fatal(err)
	}
	next, err := facet.StartTurn(ctx, epoch, workers.TurnExecution(session), session, workers.KindCron, reservedSecret)
	if err != nil || next.Generation != 3 || next.Kind != workers.KindCron {
		t.Fatalf("StartTurn after MarkUnknown = %+v, %v", next, err)
	}
	_, err = facet.StartTurn(ctx, epoch, workers.TurnExecution("missing"), "missing", workers.KindCompute, reservedSecret)
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonNotFound {
		t.Fatalf("missing session StartTurn err = %v", err)
	}
}
