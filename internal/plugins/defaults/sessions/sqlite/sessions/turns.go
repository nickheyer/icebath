package sessions

import (
	"context"
	"database/sql"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
)

// Root turn startup methods that advance runtime_generation inside the execution registration transaction so stale turns fail with
// stale_generation (ruling 3.5).

// ClaimTurn atomically claims the queued admission, reserves an execution of kind, and adopts it; reservation or adoption errors roll back
// the claim.
func (e executions) ClaimTurn(ctx context.Context, reserve workers.Reserve, session string, kind workers.Kind,
	gate authority.Gate) (*authority.ClaimedAdmission, bool, workers.Scope, error) {
	if err := reservation(reserve); err != nil {
		return nil, false, workers.Scope{}, err
	}
	if err := kind.Check(); err != nil {
		return nil, false, workers.Scope{}, err
	}
	s := e.s
	var claimed *authority.ClaimedAdmission
	var moved bool
	var scope workers.Scope
	var target string
	err := s.write(ctx, func(tx *sql.Tx) error {
		claimed, moved, scope, target = nil, false, workers.Scope{}, ""
		var err error
		if claimed, moved, err = s.claimIn(ctx, tx, reserve.Epoch, session, gate, authority.HeadAt(reserve.Admission)); err != nil || claimed == nil {
			return err
		}
		if scope, _, target, err = s.reserveIn(ctx, tx, reserve, kind); err != nil {
			return err
		}
		claim, err := scope.Claim(reserve.Claimant())
		if err != nil {
			return err
		}
		_, err = s.adoptIn(ctx, tx, reserve.Epoch, scope.Execution, scope.Session, scope.Generation, claim)
		return err
	})
	if err != nil {
		return nil, false, workers.Scope{}, typed(err, session)
	}
	switch {
	case claimed != nil && target != session:
		s.changed(session, target)
	case claimed != nil:
		s.changed(session)
	}
	return claimed, moved, scope, nil
}

// StartTurn registers a non-admitted root turn execution and increments runtime_generation, returning session_busy if another active
// execution or started admission exists in the runtime lineage (interrupted/unknown admissions do not block it).
func (e executions) StartTurn(ctx context.Context, epoch authority.Epoch, execution, session string, kind workers.Kind,
	secret string) (workers.Record, error) {
	digest, err := registration(execution, session, kind, secret)
	if err != nil {
		return workers.Record{}, err
	}
	s := e.s
	var record workers.Record
	err = s.write(ctx, func(tx *sql.Tx) error {
		record = workers.Record{}
		if err := s.fence(ctx, tx, epoch); err != nil {
			return err
		}
		if _, _, err := runtimeOf(ctx, tx, session); err != nil {
			return err
		}
		_, taken, err := executionOf(ctx, tx, execution)
		if err != nil {
			return err
		}
		if taken {
			return fault.Refuse(fault.ReasonAdmissionConflict, "execution_id", "another turn already owns this execution id")
		}
		if err := s.check(ctx, tx, session, false); err != nil {
			return err
		}
		lineage, err := runtimeLineage(ctx, tx, session)
		if err != nil {
			return err
		}
		states, err := workerStates(ctx, tx, lineageIDs(lineage))
		if err != nil {
			return err
		}
		started, err := admittedIn(ctx, tx, lineage, "started")
		if err != nil {
			return err
		}
		if started || states[string(workers.StatusRegistered)] || states[string(workers.StatusRunning)] {
			return fault.Refuse(fault.ReasonSessionBusy, "session_id", "another turn is already running in this conversation")
		}
		generation, err := bumpGeneration(ctx, tx, session)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status,
			adoption_digest) VALUES (?, ?, ?, ?, ?, 'registered', ?)`, execution, session, string(kind), int64(epoch), int64(generation),
			digest); err != nil {
			return err
		}
		record, err = executionRow{ID: execution, Session: session, Kind: string(kind), Epoch: epoch, Generation: generation,
			Status: string(workers.StatusRegistered), Digest: digest}.record()
		return err
	})
	if err != nil {
		return workers.Record{}, typed(err, session)
	}
	s.changed(session)
	return record, nil
}
