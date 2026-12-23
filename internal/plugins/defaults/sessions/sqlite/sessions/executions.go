package sessions

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
)

// executions manages the worker_executions ledger and receipt streams for active session work.
type executions struct{ s *store }

// Register records a registered execution at sequence 0 with its secret digest after validating inputs and epoch fence.
// Returns the existing record on matching idempotent replay, or refuses if lineage has pending/active work or another active execution.
func (e executions) Register(ctx context.Context, epoch authority.Epoch, execution, session string, generation authority.Generation,
	kind workers.Kind, secret string, idle bool) (workers.Record, error) {
	if _, err := registration(execution, session, kind, secret); err != nil {
		return workers.Record{}, err
	}
	var record workers.Record
	err := e.s.write(ctx, func(tx *sql.Tx) error {
		var err error
		record, err = e.s.registerIn(ctx, tx, epoch, execution, session, generation, kind, secret, idle)
		return err
	})
	if err != nil {
		return workers.Record{}, typed(err, session)
	}
	return record, nil
}

// registration validates registration identity fields and returns the normalized secret digest before hitting the store.
func registration(execution, session string, kind workers.Kind, secret string) (string, error) {
	if err := authority.Identity("execution_id", execution); err != nil {
		return "", err
	}
	if err := authority.Identity("session_id", session); err != nil {
		return "", err
	}
	if err := kind.Check(); err != nil {
		return "", err
	}
	return workers.SecretDigest(secret)
}

// registerIn executes Register inside an existing write transaction so turn admission can claim and register atomically.
// Validates inputs before checking the epoch fence and returns plain errors for the caller to wrap via typed(err, session).
func (s *store) registerIn(ctx context.Context, tx *sql.Tx, epoch authority.Epoch, execution, session string,
	generation authority.Generation, kind workers.Kind, secret string, idle bool) (workers.Record, error) {
	digest, err := registration(execution, session, kind, secret)
	if err != nil {
		return workers.Record{}, err
	}
	if err := s.fence(ctx, tx, epoch); err != nil {
		return workers.Record{}, err
	}
	_, current, err := runtimeOf(ctx, tx, session)
	if err != nil {
		return workers.Record{}, err
	}
	if current != generation {
		return workers.Record{}, &fault.Stale{Kind: fault.StaleGeneration, Entity: "session", ID: session, Field: "generation",
			Detail: "the session moved on to another turn"}
	}
	old, found, err := executionOf(ctx, tx, execution)
	if err != nil {
		return workers.Record{}, err
	}
	if found {
		same, err := workers.Proves(old.Digest, secret)
		if err != nil {
			return workers.Record{}, err
		}
		if !same || old.Session != session || old.Generation != generation || old.Kind != string(kind) || old.Epoch != epoch {
			return workers.Record{}, fault.Refuse(fault.ReasonAdmissionConflict, "execution_id",
				"another registration already owns this execution ID")
		}
		return old.record()
	}
	if err := s.check(ctx, tx, session, false); err != nil {
		return workers.Record{}, err
	}
	lineage, err := runtimeLineage(ctx, tx, session)
	if err != nil {
		return workers.Record{}, err
	}
	if idle {
		waiting, err := admittedIn(ctx, tx, lineage, "queued", "started", "unknown")
		if err != nil {
			return workers.Record{}, err
		}
		if waiting {
			return workers.Record{}, fault.Refuse(fault.ReasonStaleGeneration, "session_id",
				"session lineage has pending or active inputs")
		}
	}
	states, err := workerStates(ctx, tx, lineageIDs(lineage))
	if err != nil {
		return workers.Record{}, err
	}
	if len(states) > 0 {
		return workers.Record{}, fault.Refuse(fault.ReasonStaleGeneration, "session_id",
			"another execution owns the session lineage")
	}
	unknown, err := admittedIn(ctx, tx, lineage, "unknown")
	if err != nil {
		return workers.Record{}, err
	}
	if unknown {
		return workers.Record{}, fault.Refuse(fault.ReasonUnknownExecution, "session_id",
			"an input in the session lineage has an unknown outcome")
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status,
		adoption_digest) VALUES (?, ?, ?, ?, ?, 'registered', ?)`, execution, session, string(kind), int64(epoch), int64(generation),
		digest); err != nil {
		return workers.Record{}, err
	}
	return executionRow{ID: execution, Session: session, Kind: string(kind), Epoch: epoch, Generation: generation,
		Status: string(workers.StatusRegistered), Digest: digest}.record()
}

// Adopt transfers an execution to the current epoch after verifying the secret digest and running the epoch fence.
// Fails if terminal (stale_generation), secret mismatches (permission_denied), or reserved under a different epoch (stale_epoch);
// moves any matching linked started/unknown admission to the new epoch as started.
func (e executions) Adopt(ctx context.Context, epoch authority.Epoch, execution, session string, generation authority.Generation,
	secret string) (workers.Record, error) {
	if _, err := workers.SecretDigest(secret); err != nil {
		return workers.Record{}, err
	}
	var record workers.Record
	err := e.s.write(ctx, func(tx *sql.Tx) error {
		var err error
		record, err = e.s.adoptIn(ctx, tx, epoch, execution, session, generation, secret)
		return err
	})
	if err != nil {
		return workers.Record{}, typed(err, session)
	}
	return record, nil
}

// adoptIn executes Adopt inside an existing write transaction, validating secret before the epoch fence.
func (s *store) adoptIn(ctx context.Context, tx *sql.Tx, epoch authority.Epoch, execution, session string,
	generation authority.Generation, secret string) (workers.Record, error) {
	if _, err := workers.SecretDigest(secret); err != nil {
		return workers.Record{}, err
	}
	if err := s.fence(ctx, tx, epoch); err != nil {
		return workers.Record{}, err
	}
	row, err := workerAssignment(ctx, tx, execution, session, generation)
	if err != nil {
		return workers.Record{}, err
	}
	if row.Status == string(workers.StatusTerminal) {
		return workers.Record{}, &fault.Stale{Kind: fault.StaleGeneration, Entity: "execution", ID: execution, Field: "execution_id",
			Detail: "the execution ended"}
	}
	proved, err := workers.Proves(row.Digest, secret)
	if err != nil {
		return workers.Record{}, err
	}
	if !proved {
		return workers.Record{}, &fault.ProofRejected{Entity: "execution", ID: execution, Field: "adoption_secret",
			Detail: "the secret does not prove the execution"}
	}
	if strings.HasPrefix(execution, workers.AdmissionPrefix) && row.Epoch != epoch {
		return workers.Record{}, &fault.Stale{Kind: fault.StaleEpoch, Entity: "execution", ID: execution, Field: "epoch",
			Detail: "an execution reserved for an input is adopted only under the epoch that reserved it"}
	}
	if err := s.check(ctx, tx, session, false); err != nil {
		return workers.Record{}, err
	}
	claim := authority.Fence{Epoch: row.Epoch, Generation: generation}
	linked, err := linkedWorkerAdmission(ctx, tx, session, claim, "started", "unknown")
	if err != nil {
		return workers.Record{}, err
	}
	if linked != nil {
		moved, err := tx.ExecContext(ctx, `UPDATE admissions SET owner_epoch = ?, status = 'started' WHERE admission_id = ? AND generation = ?
			AND owner_epoch = ? AND status IN ('started', 'unknown')`, int64(epoch), linked.ID, int64(generation), int64(row.Epoch))
		if err := movedOne(moved, err, "admission_id", "the input of the execution moved on while it was adopted"); err != nil {
			return workers.Record{}, err
		}
	}
	moved, err := tx.ExecContext(ctx, `UPDATE worker_executions SET owner_epoch = ?, status = 'running' WHERE execution_id = ?`,
		int64(epoch), execution)
	if err := movedOne(moved, err, "execution_id", "the execution moved on while it was adopted"); err != nil {
		return workers.Record{}, err
	}
	row.Epoch, row.Status = epoch, string(workers.StatusRunning)
	return row.record()
}

// movedOne turns a SQLite update affecting != 1 row into a stale_generation refusal for field.
func movedOne(result sql.Result, err error, field, detail string) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	switch {
	case err != nil:
		return err
	case n != 1:
		return fault.Refuse(fault.ReasonStaleGeneration, field, detail)
	}
	return nil
}

// executionOf scans an execution record by id using shared execution columns, or returns false if not found.
func executionOf(ctx context.Context, q querier, id string) (executionRow, bool, error) {
	var r executionRow
	var epoch, generation int64
	err := q.QueryRowContext(ctx, `SELECT execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest, last_sequence
		FROM worker_executions WHERE execution_id = ?`, id).Scan(&r.ID, &r.Session, &r.Kind, &epoch, &generation, &r.Status, &r.Digest,
		&r.Sequence)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return executionRow{}, false, nil
	case err != nil:
		return executionRow{}, false, err
	}
	r.Epoch, r.Generation = authority.Epoch(epoch), authority.Generation(generation)
	return r, true, nil
}

// record builds the public workers.Record omitting the secret digest and rejecting invalid persisted enum or stream values.
func (r executionRow) record() (workers.Record, error) {
	record := workers.Record{Execution: r.ID, Session: r.Session, Kind: workers.Kind(r.Kind), Epoch: r.Epoch, Generation: r.Generation,
		Status: workers.Status(r.Status), Sequence: r.Sequence}
	if err := record.Check(); err != nil {
		return workers.Record{}, fault.Refuse(fault.ReasonStorageUnavailable, "worker_executions",
			"a stored execution has an unrecognized kind, status, or stream sequence")
	}
	return record, nil
}

// admittedIn reports whether any session in lineage has an admission in statuses via a JSON list and pending-index probe.
func admittedIn(ctx context.Context, q querier, lineage map[string]bool, statuses ...string) (bool, error) {
	listed, err := idList(lineage)
	if err != nil {
		return false, err
	}
	var one int
	err = q.QueryRowContext(ctx, `SELECT 1 FROM admissions WHERE session_id IN (SELECT value FROM json_each(?)) AND status IN (`+
		marks(len(statuses))+`) LIMIT 1`, append([]any{listed}, strings2any(statuses)...)...).Scan(&one)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, err
	}
	return true, nil
}
