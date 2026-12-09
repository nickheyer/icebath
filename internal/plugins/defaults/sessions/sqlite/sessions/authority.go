package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// The steps below are the shared transaction steps of the runtime authority: the epoch fence, the session and admission row reads, the
// steering transfer, the queued replacement binding, the mutation receipt replay, the worker assignment checks, the tombstone reads and
// the exact retry of an input to a deleted session. Each runs inside the transaction of the verb that calls it, and its refusals are
// errors from package fault

// earnsFences gives the store the Fences capability, because every fenced verb checks the epoch inside its write transaction
func (*store) earnsFences() {}

// fence refuses a write that carries an epoch this process does not hold, with a *fault.Stale of kind stale_epoch: an epoch no process
// began on the file, an epoch that was retired, or the epoch of another process. A fenced verb runs it inside its write transaction and
// then runs check for each session it writes, so the epoch and the owner of the session agree. A read that answers only an epoch holder
// runs it on its read connection
func (s *store) fence(ctx context.Context, q querier, epoch authority.Epoch) error {
	var holder string
	var retired sql.NullFloat64
	err := q.QueryRowContext(ctx, `SELECT holder, retired_at FROM runtime_epochs WHERE epoch = ?`, int64(epoch)).Scan(&holder, &retired)
	stale := func(detail string) error {
		return &fault.Stale{Kind: fault.StaleEpoch, Entity: "epoch", ID: epoch.String(), Field: "epoch", Detail: detail}
	}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return stale("no process began this epoch on the session store")
	case err != nil:
		return err
	case retired.Valid:
		return stale("the epoch was retired")
	case holder != s.self():
		return stale("another process holds the epoch")
	}
	return nil
}

// typed returns err in its authority class when err is a plain refusal of the shared steps or of a body they run: a fence reason becomes a
// *fault.Stale, unknown_execution a *fault.UnknownExecution for the session, and permission_denied a *fault.ProofRejected, each with the
// field and the detail of the refusal. An error already typed, every other refusal and every store failure come back unchanged. A verb of
// the runtime authority returns typed(err, session) for the session it acts on
func typed(err error, session string) error {
	refusal, ok := err.(*fault.Refusal)
	if !ok {
		return err
	}
	switch refusal.Reason {
	case fault.ReasonStaleEpoch, fault.ReasonStaleGeneration, fault.ReasonRevisionConflict:
		return &fault.Stale{Kind: fault.StaleKind(refusal.Reason), Entity: "authority", Field: refusal.Field, Detail: refusal.Detail}
	case fault.ReasonUnknownExecution:
		return &fault.UnknownExecution{Entity: "session", ID: session, Field: refusal.Field, Detail: refusal.Detail}
	case fault.ReasonPermissionDenied:
		return &fault.ProofRejected{Entity: "authority", Field: refusal.Field, Detail: refusal.Detail}
	}
	return err
}

// runtimeOf returns the revision and the turn generation of the session, and a not_found refusal when the store has no such session
func runtimeOf(ctx context.Context, q querier, id string) (authority.Revision, authority.Generation, error) {
	var revision, generation int64
	err := q.QueryRowContext(ctx, `SELECT runtime_revision, runtime_generation FROM sessions WHERE id = ?`, id).Scan(&revision, &generation)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, fault.Refuse(fault.ReasonNotFound, "session_id", "no session has this id")
	}
	return authority.Revision(revision), authority.Generation(generation), err
}

// ledgerRow is one input on the admission ledger as the shared steps read it: a live row of admissions, or the tombstone that a delete
// left in retired_admissions of a settled input of the deleted session. A tombstone reads as a terminal input with an empty payload, no
// lineage, a compacted result and its retirement time
type ledgerRow struct {
	Seq       int64
	ID        string
	Request   string
	Principal authority.Principal
	Session   string
	// Lineage and Payload are the stored JSON texts: the sessions the input ran through, oldest first, and the input itself
	Lineage, Payload string
	Digest           string
	Intent           string
	Status           string
	// Outcome is empty until the input settles
	Outcome string
	// Epoch and Generation are the fence of the turn that took the input, each NULL until a claim sets it
	Epoch, Generation sql.NullInt64
	// Created is 0 for a tombstone
	Created  float64
	Started  sql.NullFloat64
	Attempts int64
	Result   sql.NullString
	Settled  sql.NullFloat64
	// Compacted is set once a compaction pass visited the settled input: its stored result lost its transcript copies, or it had no stored
	// result or none that decodes
	Compacted bool
	// Retired is when a delete moved the input to the tombstones, and 0 for a live row
	Retired float64
}

// ledgerColumns and tombstoneColumns select a live row of admissions and a row of retired_admissions in the order scanLedger reads
const (
	ledgerColumns = `seq, admission_id, request_id, principal_id, session_id, lineage_json, payload_json, payload_digest, intent, status,
	COALESCE(outcome, ''), owner_epoch, generation, created_at, started_at, attempts, result_json, settled_at, compacted, 0`
	tombstoneColumns = `seq, admission_id, request_id, principal_id, session_id, '[]', '{}', payload_digest, intent, 'terminal',
	COALESCE(outcome, ''), owner_epoch, generation, 0, NULL, 0, result_json, NULL, 1, retired_at`
)

// scanLedger reads one row that ledgerColumns or tombstoneColumns selected
func scanLedger(scan func(dest ...any) error) (ledgerRow, error) {
	var r ledgerRow
	var principal string
	err := scan(&r.Seq, &r.ID, &r.Request, &principal, &r.Session, &r.Lineage, &r.Payload, &r.Digest, &r.Intent, &r.Status, &r.Outcome,
		&r.Epoch, &r.Generation, &r.Created, &r.Started, &r.Attempts, &r.Result, &r.Settled, &r.Compacted, &r.Retired)
	r.Principal = authority.Principal(principal)
	return r, err
}

// admission returns the row as callers read it, with the stored payload read back the way a digest reads it, so an int stays an int and
// a lone surrogate stays. A stored payload that is not a JSON object, and a stored intent or status outside the words the ledger writes,
// are refused as storage_unavailable
func (r ledgerRow) admission() (authority.Admission, error) {
	value, err := jsonx.DecodeLoose([]byte(r.Payload))
	payload, object := value.(*jsonx.Object)
	if err != nil || !object {
		return authority.Admission{}, fault.Refuse(fault.ReasonStorageUnavailable, "payload_json", "the stored payload of an input is not a JSON object")
	}
	if authority.AdmissionIntent(r.Intent).Check() != nil || authority.AdmissionStatus(r.Status).Check() != nil {
		return authority.Admission{}, fault.Refuse(fault.ReasonStorageUnavailable, "status",
			"the stored intent or status of an input is not one the ledger writes")
	}
	a := authority.Admission{
		Seq:        r.Seq,
		ID:         r.ID,
		Request:    r.Request,
		Principal:  r.Principal,
		Session:    r.Session,
		Payload:    payload,
		Intent:     authority.AdmissionIntent(r.Intent),
		Status:     authority.AdmissionStatus(r.Status),
		Outcome:    authority.AdmissionOutcome(r.Outcome),
		OwnerEpoch: authority.Epoch(r.Epoch.Int64),
		Generation: authority.Generation(r.Generation.Int64),
		Attempts:   int(r.Attempts),
	}
	if r.Created != 0 {
		a.Created = fromSeconds(r.Created)
	}
	if r.Started.Valid {
		a.Started = fromSeconds(r.Started.Float64)
	}
	if r.Settled.Valid {
		a.Settled = fromSeconds(r.Settled.Float64)
	}
	if r.Retired != 0 {
		a.Retired = fromSeconds(r.Retired)
	}
	return a, nil
}

// lineage returns the sessions the input ran through, oldest first
func (r ledgerRow) lineage() ([]string, error) {
	var ids []string
	if err := json.Unmarshal([]byte(r.Lineage), &ids); err != nil {
		return nil, fault.Refuse(fault.ReasonStorageUnavailable, "lineage_json", "the stored lineage of an input is not a list of session ids")
	}
	return ids, nil
}

// admissionRow returns the input with the admission id: its live row, else the tombstone a delete left of it, else a not_found refusal
func admissionRow(ctx context.Context, q querier, id string) (ledgerRow, error) {
	r, err := scanLedger(q.QueryRowContext(ctx, `SELECT `+ledgerColumns+` FROM admissions WHERE admission_id = ?`, id).Scan)
	if !errors.Is(err, sql.ErrNoRows) {
		return r, err
	}
	r, found, err := retiredAdmission(ctx, q, id)
	switch {
	case err != nil:
		return ledgerRow{}, err
	case !found:
		return ledgerRow{}, fault.Refuse(fault.ReasonNotFound, "admission_id", "no input has this admission id")
	}
	return r, nil
}

// retiredAdmission returns the tombstone of the input with the admission id, and false when a delete left none
func retiredAdmission(ctx context.Context, q querier, id string) (ledgerRow, bool, error) {
	r, err := scanLedger(q.QueryRowContext(ctx, `SELECT `+tombstoneColumns+` FROM retired_admissions WHERE admission_id = ?`, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return ledgerRow{}, false, nil
	}
	return r, err == nil, err
}

// retireAdmissionWorkers ends the executions of the turn that took the settled input: those on the session the input was sent to and
// those on the session its lineage reached last, where a reset or a summary moved the turn, at the generation of the input and the
// epoch given. An execution that never wrote its finish has its descendants ended and its read receipts retired with it
func retireAdmissionWorkers(ctx context.Context, tx *sql.Tx, row ledgerRow, owner authority.Epoch) error {
	lineage, err := row.lineage()
	if err != nil {
		return err
	}
	last := row.Session
	if len(lineage) > 0 {
		last = lineage[len(lineage)-1]
	}
	scope := `session_id IN (?, ?) AND generation = ? AND owner_epoch = ?`
	args := []any{row.Session, last, row.Generation, int64(owner)}
	rows, err := tx.QueryContext(ctx, `SELECT execution_id FROM worker_executions WHERE `+scope+` AND status <> 'terminal'`, args...)
	if err != nil {
		return err
	}
	open, err := collect(rows)
	if err != nil {
		return err
	}
	for _, execution := range open {
		if err := compactTerminal(ctx, tx, execution); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE worker_executions SET status = 'terminal' WHERE `+scope, args...)
	return err
}

// cancelQueued settles the queued input as cancelled
func cancelQueued(ctx context.Context, tx *sql.Tx, admission string) error {
	_, err := tx.ExecContext(ctx, `UPDATE admissions SET status = 'terminal', outcome = ?, settled_at = ? WHERE admission_id = ?`,
		string(authority.OutcomeCancelled), now(), admission)
	return err
}

// requeueTransfer returns a steering transfer that is still bound to the claim to its place in the queue, which its seq keeps, and
// reports whether it did
func requeueTransfer(ctx context.Context, tx *sql.Tx, admission string, claim authority.Fence) (bool, error) {
	moved, err := tx.ExecContext(ctx, `UPDATE admissions SET status = 'queued', outcome = NULL, generation = NULL, settled_at = NULL
		WHERE admission_id = ? AND status = 'terminal' AND outcome = ? AND owner_epoch = ? AND generation = ?`,
		admission, string(authority.OutcomeSteering), int64(claim.Epoch), int64(claim.Generation))
	if err != nil {
		return false, err
	}
	n, err := moved.RowsAffected()
	return n == 1, err
}

// settleSteerTransfers settles the steering transfers bound to the claim, inside the write that settles the claim with the outcome.
// Transfers holds each admission id with whether its text reached the agent of the claim. A delivered text settles steered when the
// claim completed and interrupted under any other outcome, and is never replayed. A text that was not delivered returns to the queue
func settleSteerTransfers(ctx context.Context, tx *sql.Tx, claim authority.Fence, transfers map[string]bool,
	outcome authority.AdmissionOutcome) error {
	settled := authority.OutcomeInterrupted
	if outcome == authority.OutcomeCompleted {
		settled = authority.OutcomeSteered
	}
	for _, admission := range slices.Sorted(maps.Keys(transfers)) {
		if !transfers[admission] {
			if _, err := requeueTransfer(ctx, tx, admission, claim); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE admissions SET outcome = ?, settled_at = ? WHERE admission_id = ? AND status = 'terminal'
			AND outcome = ? AND owner_epoch = ? AND generation = ?`, string(settled), now(), admission, string(authority.OutcomeSteering),
			int64(claim.Epoch), int64(claim.Generation)); err != nil {
			return err
		}
	}
	return nil
}

// replacementKey returns the state_meta key that binds a replacing input, by its sender, session and request id, to the queued input it
// retired
func replacementKey(principal authority.Principal, session, request string) (string, error) {
	digest, err := authority.Fingerprint(session, map[string]any{"principal": string(principal), "request": request})
	if err != nil {
		return "", err
	}
	return replacementPrefix + digest, nil
}

// retireReplaced cancels the queued input that a replacing input takes the place of, inside the write that admits the replacement at
// the end of the queue, and binds the replacement to it. An input that is no longer queued is refused as admission_started
func retireReplaced(ctx context.Context, tx *sql.Tx, admission, binding string) error {
	row, err := admissionRow(ctx, tx, admission)
	if err != nil {
		return err
	}
	if row.Status != "queued" {
		return fault.Refuse(fault.ReasonAdmissionStarted, "admission_id", "the input to replace has left the queue")
	}
	if err := cancelQueued(ctx, tx, admission); err != nil {
		return err
	}
	return setMeta(ctx, tx, binding, admission)
}

// checkReplaced refuses the exact replay of a replacement as admission_conflict unless the binding names the input it retired
func checkReplaced(ctx context.Context, q querier, admission, binding string) error {
	bound, found, err := meta(ctx, q, binding)
	switch {
	case err != nil:
		return err
	case !found || bound != admission:
		return fault.Refuse(fault.ReasonAdmissionConflict, "replacement", "this request id replaced another queued input")
	}
	return nil
}

// replayReceipt returns the stored result of the receipted change with the fingerprint, and false when no change with it committed. A
// stored receipt is the JSON object {"digest": <digest of the change>, "result": <its result>}. A change with the same fingerprint and
// another digest is another request under a spent request id, refused as admission_conflict
func replayReceipt(ctx context.Context, q querier, fingerprint, digest string) (json.RawMessage, bool, error) {
	var stored string
	err := q.QueryRowContext(ctx, `SELECT receipt_json FROM mutation_receipts WHERE fingerprint = ?`, fingerprint).Scan(&stored)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	var receipt struct {
		Digest string          `json:"digest"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal([]byte(stored), &receipt); err != nil {
		return nil, false, fault.Refuse(fault.ReasonStorageUnavailable, "receipt_json", "a stored change receipt is not a JSON object")
	}
	if receipt.Digest != digest {
		return nil, false, fault.Refuse(fault.ReasonAdmissionConflict, "receipt", "this request id was already used for another change")
	}
	return receipt.Result, true, nil
}

// executionRow is a worker execution as the shared steps read it
type executionRow struct {
	ID, Session, Kind string
	Epoch             authority.Epoch
	Generation        authority.Generation
	Status            string
	// Digest is the digest of the adoption secret, which only the adoption proof reads and no answer carries
	Digest string
	// Sequence is the place in the stream of the last receipt the execution committed
	Sequence int64
}

// workerAssignment returns the execution, refused as not_found when the store has none with the id, as permission_denied when it
// belongs to another session, and as stale_generation when the generation is not the one of the execution and of its session
func workerAssignment(ctx context.Context, q querier, execution, session string, generation authority.Generation) (executionRow, error) {
	var r executionRow
	var epoch, turn int64
	err := q.QueryRowContext(ctx, `SELECT execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest, last_sequence
		FROM worker_executions WHERE execution_id = ?`, execution).Scan(&r.ID, &r.Session, &r.Kind, &epoch, &turn, &r.Status, &r.Digest, &r.Sequence)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return executionRow{}, fault.Refuse(fault.ReasonNotFound, "execution_id", "no execution has this id")
	case err != nil:
		return executionRow{}, err
	}
	r.Epoch, r.Generation = authority.Epoch(epoch), authority.Generation(turn)
	if r.Session != session {
		return executionRow{}, &fault.ProofRejected{Entity: "execution", ID: execution, Field: "session_id",
			Detail: "the execution belongs to another session"}
	}
	if r.Generation != generation {
		return executionRow{}, &fault.Stale{Kind: fault.StaleGeneration, Entity: "execution", ID: execution, Field: "generation",
			Detail: "the execution runs another turn"}
	}
	_, current, err := runtimeOf(ctx, q, session)
	if err != nil {
		return executionRow{}, err
	}
	if current != generation {
		return executionRow{}, &fault.Stale{Kind: fault.StaleGeneration, Entity: "session", ID: session, Field: "generation",
			Detail: "the session moved on to a newer turn"}
	}
	return r, nil
}

// linkedWorkerAdmission returns the input whose turn the claim runs on the session, with one of the statuses: an input sent to the
// session, or one whose lineage reached it. It returns nil when no input matches, and refuses more than one as admission_conflict
func linkedWorkerAdmission(ctx context.Context, q querier, session string, claim authority.Fence, statuses ...string) (*ledgerRow, error) {
	args := append([]any{int64(claim.Generation), int64(claim.Epoch)}, strings2any(statuses)...)
	args = append(args, session, session)
	rows, err := q.QueryContext(ctx, `SELECT `+ledgerColumns+` FROM admissions WHERE generation = ? AND owner_epoch = ? AND status IN (`+
		marks(len(statuses))+`) AND (session_id = ? OR EXISTS (SELECT 1 FROM json_each(admissions.lineage_json) WHERE value = ?)) ORDER BY seq`,
		args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var found []ledgerRow
	for rows.Next() {
		r, err := scanLedger(rows.Scan)
		if err != nil {
			return nil, err
		}
		found = append(found, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
		return &found[0], nil
	}
	return nil, fault.Refuse(fault.ReasonAdmissionConflict, "admission", "more than one input owns the turn of this execution")
}

// retryRetired answers an input sent to a session that a delete retired, from the retired copy of the input, on one read under the
// epoch fence. It runs Input.Prepare first, so the digest leaves out the client stamp as at admission. It returns nil when the session is
// not retired, and the caller admits the input on the live session. For a retired session it returns the retired copy with the same
// sender and request id, refuses as not_found when the delete kept none, and refuses with authority.AdmittedConflict when the kept input
// had another payload or intent. It finds an identity and authorizes nothing: the caller checks the sender's grant before it runs, and
// writes nothing on its answer
func (s *store) retryRetired(ctx context.Context, in authority.Input) (*authority.Admission, error) {
	_, digest, err := in.Prepare()
	if err != nil {
		return nil, err
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	if err := s.fence(ctx, db, in.Epoch); err != nil {
		return nil, err
	}
	retired, err := retiredIn(ctx, db, in.Session)
	if err != nil {
		return nil, err
	}
	if !retired {
		return nil, nil
	}
	row, err := scanLedger(db.QueryRowContext(ctx, `SELECT `+tombstoneColumns+` FROM retired_admissions WHERE principal_id = ? AND session_id = ?
		AND request_id = ?`, string(in.Principal), in.Session, in.Request).Scan)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, fault.Refuse(fault.ReasonNotFound, "request_id", "the deleted session kept no input with this request id")
	case err != nil:
		return nil, err
	case row.Digest != digest:
		return nil, authority.AdmittedConflict()
	}
	kept, err := row.admission()
	if err != nil {
		return nil, err
	}
	return &kept, nil
}
