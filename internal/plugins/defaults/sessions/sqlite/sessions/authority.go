package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Shared transaction helpers for runtime authority checks: epoch fencing, admission/session lookups,
// steer transfers, replacement bindings, receipt replay, worker assignments, and retired-session retries.
// Each runs within the caller's transaction and returns errors from package fault.

// earnsFences marks store as implementing Fences.
func (*store) earnsFences() {}

// fence rejects writes if the epoch is unknown, retired, or owned by another process, returning *fault.Stale (stale_epoch).
// Fenced verbs check this inside the transaction alongside per-session ownership, and fenced reads check it on the read connection.
func (s *store) fence(ctx context.Context, q querier, epoch authority.Epoch) error {
	var holder string
	var retired sql.NullFloat64
	err := q.QueryRowContext(ctx, `SELECT holder, retired_at FROM runtime_epochs WHERE epoch = ?`, int64(epoch)).Scan(&holder, &retired)
	stale := func(detail string) error {
		return &fault.Stale{Kind: fault.StaleEpoch, Entity: "epoch", ID: epoch.String(), Field: "epoch", Detail: detail}
	}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return stale("epoch not registered on session store")
	case err != nil:
		return err
	case retired.Valid:
		return stale("epoch was retired")
	case holder != s.self():
		return stale("epoch owned by another process")
	}
	return nil
}

// typed converts raw *fault.Refusal authority codes into typed fault errors (*fault.Stale, *fault.UnknownExecution,
// or *fault.ProofRejected), leaving already-typed errors and storage errors unchanged.
func typed(err error, session string) error {
	refusal, ok := err.(*fault.Refusal)
	if !ok {
		return err
	}
	switch refusal.Reason {
	case fault.ReasonStaleEpoch, fault.ReasonStaleGeneration, fault.ReasonRevisionConflict:
		return &fault.Stale{Kind: fault.StaleKind(refusal.Reason), Entity: "authority", Field: refusal.Field, Detail: refusal.Detail}
	case fault.ReasonUnknownExecution:
		return &fault.UnknownExecution{Entity: "session", ID: session, Field: refusal.Field, Detail: refusal.Detail, Session: refusal.Session}
	case fault.ReasonPermissionDenied:
		return &fault.ProofRejected{Entity: "authority", Field: refusal.Field, Detail: refusal.Detail}
	}
	return err
}

// runtimeOf returns the session's runtime revision and turn generation, or a not_found refusal if missing.
func runtimeOf(ctx context.Context, q querier, id string) (authority.Revision, authority.Generation, error) {
	var revision, generation int64
	err := q.QueryRowContext(ctx, `SELECT runtime_revision, runtime_generation FROM sessions WHERE id = ?`, id).Scan(&revision, &generation)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, fault.Refuse(fault.ReasonNotFound, "session_id", "session not found")
	}
	return authority.Revision(revision), authority.Generation(generation), err
}

// ledgerRow represents a live row in admissions or a retired tombstone in retired_admissions.
type ledgerRow struct {
	Seq       int64
	ID        string
	Request   string
	Principal authority.Principal
	Session   string
	// Lineage and Payload store raw JSON for traversed session IDs (oldest first) and admission payload.
	Lineage, Payload string
	Digest           string
	Intent           string
	Status           string
	// Outcome is empty until settlement.
	Outcome string
	// Epoch and Generation identify the claiming turn, or NULL while queued.
	Epoch, Generation sql.NullInt64
	// Created is 0 for tombstones.
	Created  float64
	Started  sql.NullFloat64
	Attempts int64
	Result   sql.NullString
	Settled  sql.NullFloat64
	// Compacted is true once compaction pruned result transcript copies or when no decodable result exists.
	Compacted bool
	// Retired is the retirement timestamp for tombstones, or 0 for live rows.
	Retired float64
}

// ledgerColumns and tombstoneColumns select matching column projections for scanLedger.
const (
	ledgerColumns = `seq, admission_id, request_id, principal_id, session_id, lineage_json, payload_json, payload_digest, intent, status,
	COALESCE(outcome, ''), owner_epoch, generation, created_at, started_at, attempts, result_json, settled_at, compacted, 0`
	tombstoneColumns = `seq, admission_id, request_id, principal_id, session_id, '[]', '{}', payload_digest, intent, 'terminal',
	COALESCE(outcome, ''), owner_epoch, generation, 0, NULL, 0, result_json, NULL, 1, retired_at`
)

// scanLedger scans a row projected by ledgerColumns or tombstoneColumns.
func scanLedger(scan func(dest ...any) error) (ledgerRow, error) {
	var r ledgerRow
	var principal string
	err := scan(&r.Seq, &r.ID, &r.Request, &principal, &r.Session, &r.Lineage, &r.Payload, &r.Digest, &r.Intent, &r.Status, &r.Outcome,
		&r.Epoch, &r.Generation, &r.Created, &r.Started, &r.Attempts, &r.Result, &r.Settled, &r.Compacted, &r.Retired)
	r.Principal = authority.Principal(principal)
	return r, err
}

// admission decodes a ledgerRow into an authority.Admission using loose JSON decoding to preserve integer and surrogate forms.
func (r ledgerRow) admission() (authority.Admission, error) {
	value, err := jsonx.DecodeLoose([]byte(r.Payload))
	payload, object := value.(*jsonx.Object)
	if err != nil || !object {
		return authority.Admission{}, fault.Refuse(fault.ReasonStorageUnavailable, "payload_json", "stored admission payload is not a JSON object")
	}
	if authority.AdmissionIntent(r.Intent).Check() != nil || authority.AdmissionStatus(r.Status).Check() != nil {
		return authority.Admission{}, fault.Refuse(fault.ReasonStorageUnavailable, "status",
			"stored admission intent or status is invalid")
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

// lineage decodes the session IDs traversed by the admission in chronological order.
func (r ledgerRow) lineage() ([]string, error) {
	var ids []string
	if err := json.Unmarshal([]byte(r.Lineage), &ids); err != nil {
		return nil, fault.Refuse(fault.ReasonStorageUnavailable, "lineage_json", "stored admission lineage is not a JSON session list")
	}
	return ids, nil
}

// admissionRow loads a live admission or its retired tombstone by ID, returning not_found if neither exists.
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
		return ledgerRow{}, fault.Refuse(fault.ReasonNotFound, "admission_id", "admission not found")
	}
	return r, nil
}

// retiredAdmission loads a retired tombstone by admission ID, returning false if absent.
func retiredAdmission(ctx context.Context, q querier, id string) (ledgerRow, bool, error) {
	r, err := scanLedger(q.QueryRowContext(ctx, `SELECT `+tombstoneColumns+` FROM retired_admissions WHERE admission_id = ?`, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return ledgerRow{}, false, nil
	}
	return r, err == nil, err
}

// retireAdmissionWorkers marks worker executions for the settled turn's original and final lineage sessions as terminal
// and compacts any unfinished executions' descendants and receipts.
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

// cancelQueued settles a queued admission as cancelled.
func cancelQueued(ctx context.Context, tx *sql.Tx, admission string) error {
	_, err := tx.ExecContext(ctx, `UPDATE admissions SET status = 'terminal', outcome = ?, settled_at = ? WHERE admission_id = ?`,
		string(authority.OutcomeCancelled), now(), admission)
	return err
}

// requeueTransfer restores an undelivered steering admission bound to claim back to queued at its original seq.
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

// settleSteerTransfers settles steering admissions bound to claim: delivered transfers settle as steered (on completion)
// or interrupted (otherwise), while undelivered transfers return to queued.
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

// replacementKey computes the state_meta key mapping a replacement request to the queued admission it replaced.
func replacementKey(principal authority.Principal, session, request string) (string, error) {
	digest, err := authority.Fingerprint(session, map[string]any{"principal": string(principal), "request": request})
	if err != nil {
		return "", err
	}
	return replacementPrefix + digest, nil
}

// retireReplaced cancels a still-queued admission being replaced and binds it to the replacement key,
// failing with admission_started if already claimed or terminal.
func retireReplaced(ctx context.Context, tx *sql.Tx, admission, binding string) error {
	row, err := admissionRow(ctx, tx, admission)
	if err != nil {
		return err
	}
	if row.Status != "queued" {
		return fault.Refuse(fault.ReasonAdmissionStarted, "admission_id", "admission to replace is no longer queued")
	}
	if err := cancelQueued(ctx, tx, admission); err != nil {
		return err
	}
	return setMeta(ctx, tx, binding, admission)
}

// checkReplaced verifies on replay that binding points to admission, failing with admission_conflict otherwise.
func checkReplaced(ctx context.Context, q querier, admission, binding string) error {
	bound, found, err := meta(ctx, q, binding)
	switch {
	case err != nil:
		return err
	case !found || bound != admission:
		return fault.Refuse(fault.ReasonAdmissionConflict, "replacement", "request ID already replaced a different queued admission")
	}
	return nil
}

// replayReceipt returns the stored mutation receipt for fingerprint if digest matches, failing with
// admission_conflict when a different mutation reuses the same request ID.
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
		return nil, false, fault.Refuse(fault.ReasonStorageUnavailable, "receipt_json", "stored mutation receipt is not a JSON object")
	}
	if receipt.Digest != digest {
		return nil, false, fault.Refuse(fault.ReasonAdmissionConflict, "receipt", "request ID was already used for a different mutation")
	}
	return receipt.Result, true, nil
}

// executionRow stores worker_executions fields needed by shared authority checks.
type executionRow struct {
	ID, Session, Kind string
	Epoch             authority.Epoch
	Generation        authority.Generation
	Status            string
	// Digest stores the adoption-secret hash verified only during proof checks.
	Digest string
	// Sequence is the last committed receipt stream sequence number.
	Sequence int64
}

// workerAssignment loads a worker execution and verifies its session and current turn generation.
func workerAssignment(ctx context.Context, q querier, execution, session string, generation authority.Generation) (executionRow, error) {
	var r executionRow
	var epoch, turn int64
	err := q.QueryRowContext(ctx, `SELECT execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest, last_sequence
		FROM worker_executions WHERE execution_id = ?`, execution).Scan(&r.ID, &r.Session, &r.Kind, &epoch, &turn, &r.Status, &r.Digest, &r.Sequence)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return executionRow{}, fault.Refuse(fault.ReasonNotFound, "execution_id", "execution not found")
	case err != nil:
		return executionRow{}, err
	}
	r.Epoch, r.Generation = authority.Epoch(epoch), authority.Generation(turn)
	if r.Session != session {
		return executionRow{}, &fault.ProofRejected{Entity: "execution", ID: execution, Field: "session_id",
			Detail: "execution belongs to another session"}
	}
	if r.Generation != generation {
		return executionRow{}, &fault.Stale{Kind: fault.StaleGeneration, Entity: "execution", ID: execution, Field: "generation",
			Detail: "execution belongs to another turn"}
	}
	_, current, err := runtimeOf(ctx, q, session)
	if err != nil {
		return executionRow{}, err
	}
	if current != generation {
		return executionRow{}, &fault.Stale{Kind: fault.StaleGeneration, Entity: "session", ID: session, Field: "generation",
			Detail: "session advanced to a newer turn"}
	}
	return r, nil
}

// linkedWorkerAdmission returns the admission matching claim and statuses on session or its lineage,
// or nil if absent, failing with admission_conflict if multiple match.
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
	return nil, fault.Refuse(fault.ReasonAdmissionConflict, "admission", "multiple admissions claim the same execution turn")
}

// retryRetired looks up a retired-session tombstone matching in's principal, session, and request ID under the epoch fence.
// It returns nil when the session is not retired, not_found when no matching tombstone exists, or authority.AdmittedConflict on digest mismatch.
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
		return nil, fault.Refuse(fault.ReasonNotFound, "request_id", "no tombstone found for request ID in retired session")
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
