package sessions

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
)

// executions is the facet of the execution ledger: the executions that run agent work for sessions, and the receipt streams they write
// their sessions through
type executions struct{ s *store }

// Register inserts a registered execution of the kind on the session under the epoch, at sequence 0, keeping the digest of its secret.
// An execution id, session id or secret that is not identity text and a kind that is not one of workers.Kinds are invalid_params
// refusals before the store, also under a stale epoch. In one write it then runs the epoch fence, refuses a session the store does not
// have as not_found and a generation other than the session's as stale_generation, and answers an existing row of the execution id with
// itself when its session, generation, kind, epoch and secret are these, which is admission_conflict otherwise: the same registration
// under a newer epoch is no replay, because only an adoption moves an execution to another epoch. Across the runtime lineage of the
// session, idle refuses a queued, started or unknown input, any live execution refuses as stale_generation, and an input with an unknown
// outcome refuses as unknown_execution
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

// registration returns the digest a registration keeps of the secret, after the checks it runs before the store: the execution id, the
// session id and the secret must be identity text and the kind one of workers.Kinds, each else an invalid_params refusal for its field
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

// registerIn is Register inside a write that the caller runs, so a turn start can claim its session, move the turn generation and
// register its execution in one transaction. It runs the checks of registration again before the epoch fence, and returns its refusals
// plain: the caller returns typed(err, session) from its verb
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
				"another registration already holds this execution id")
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
				"inputs wait for the conversation of the session or run in it")
		}
	}
	states, err := workerStates(ctx, tx, lineageIDs(lineage))
	if err != nil {
		return workers.Record{}, err
	}
	if len(states) > 0 {
		return workers.Record{}, fault.Refuse(fault.ReasonStaleGeneration, "session_id",
			"another execution holds the conversation of the session")
	}
	unknown, err := admittedIn(ctx, tx, lineage, "unknown")
	if err != nil {
		return workers.Record{}, err
	}
	if unknown {
		return workers.Record{}, fault.Refuse(fault.ReasonUnknownExecution, "session_id",
			"an input to the conversation of the session has an unknown outcome")
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status,
		adoption_digest) VALUES (?, ?, ?, ?, ?, 'registered', ?)`, execution, session, string(kind), int64(epoch), int64(generation),
		digest); err != nil {
		return workers.Record{}, err
	}
	return executionRow{ID: execution, Session: session, Kind: string(kind), Epoch: epoch, Generation: generation,
		Status: string(workers.StatusRegistered), Digest: digest}.record()
}

// Adopt moves the execution under the epoch on proof of its secret: the secret a registration kept the digest of, or the claim of a
// reserved execution. A secret that is not identity text is an invalid_params refusal before the store. In one write it then runs the
// epoch fence and the assignment, refuses a terminal execution as stale_generation and a secret that does not prove the stored digest
// as permission_denied, and refuses an execution reserved for an input that another epoch owns as stale_epoch: such an execution reports
// to the epoch that reserved it and ends with it, so a late handshake can't make the input that takeover left unknown run again with
// nobody to settle it. The one started or unknown input linked to the session at the generation and the old epoch moves to the epoch as
// started, where two linked inputs are admission_conflict, and the execution runs under the epoch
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

// adoptIn is Adopt inside a write that the caller runs, so an adoption joins the transaction that needs it. It refuses a secret that is
// not identity text before the epoch fence, and returns its refusals plain: the caller returns typed(err, session) from its verb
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

// movedOne returns the error of the statement, and a stale_generation refusal for the field when the statement changed a number of
// rows other than one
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

// executionOf returns the execution with the id as the shared steps read it, and false when the store has none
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

// record returns the execution as the contract answers it, without the digest of its secret. The schema keeps a kind, a status and a
// place in the stream that pass the check, so a row that fails it was written past the store and is refused as storage_unavailable
func (r executionRow) record() (workers.Record, error) {
	record := workers.Record{Execution: r.ID, Session: r.Session, Kind: workers.Kind(r.Kind), Epoch: r.Epoch, Generation: r.Generation,
		Status: workers.Status(r.Status), Sequence: r.Sequence}
	if err := record.Check(); err != nil {
		return workers.Record{}, fault.Refuse(fault.ReasonStorageUnavailable, "worker_executions",
			"a stored execution has a kind, a status or a place in its stream that the store never writes")
	}
	return record, nil
}

// admittedIn reports whether an input with one of the statuses waits for, runs in or ran in a session of the runtime lineage. The ids go
// in as one JSON list, and the lookup is one probe of the pending index per session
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
