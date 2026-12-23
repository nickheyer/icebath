package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Admission ledger operations backed by the admissions table.
// Shared transaction helpers live in authority.go, pre-insert extras and result encoding in
// admission_extras.go, read queries in admission_reads.go, and media tracking in admission_media.go.

// ledger implements authority.Admissions over *store.
type ledger struct{ s *store }

// earnsAdmissions marks *store as providing the Admissions capability.
func (*store) earnsAdmissions() {}

const (
	// ledgerAttempt separates the base admission execution ID from a reclaimed attempt number, and
	// ledgerAttemptEnd is the exclusive upper-bound character for range queries over attempt IDs.
	ledgerAttempt    = "#"
	ledgerAttemptEnd = "$"
)

// Admit queues an input and reports whether a new row was created.
// Retired sessions return tombstones, exact retries return existing rows, and new inputs
// undergo capacity, gate, and extra checks before insertion.
func (l ledger) Admit(ctx context.Context, in authority.Input) (authority.Admission, bool, error) {
	s := l.s
	payload, digest, err := in.Prepare()
	if err != nil {
		return authority.Admission{}, false, err
	}
	retired, err := s.retryRetired(ctx, in)
	if err != nil {
		return authority.Admission{}, false, typed(err, in.Session)
	}
	if retired != nil {
		return *retired, false, nil
	}
	if in.Hosted != nil {
		if err := in.Hosted.Ready(ctx); err != nil {
			return authority.Admission{}, false, err
		}
	}
	var held []func()
	letGo := func() {
		for _, release := range held {
			release()
		}
		held = nil
	}
	var row ledgerRow
	var created bool
	var touched []string
	err = s.write(ctx, func(tx *sql.Tx) error {
		// Release any guard locks from a rolled-back attempt before retrying.
		letGo()
		touched = nil
		var err error
		row, created, err = s.admitIn(ctx, tx, in, payload, digest, s.admissionExtras(ctx, in, &held, &touched))
		return err
	})
	letGo()
	if err != nil {
		return authority.Admission{}, false, typed(err, in.Session)
	}
	if len(touched) > 0 {
		s.changed(touched...)
	}
	admission, err := row.admission()
	return admission, created, err
}

// admitIn inserts or replays an input inside a transaction, checking epoch fence, session state,
// existing request ID/digest, queue capacity, gate, and extras in contract order.
func (s *store) admitIn(ctx context.Context, tx *sql.Tx, in authority.Input, payload, digest string,
	extras func(tx *sql.Tx) error) (ledgerRow, bool, error) {
	if err := s.fence(ctx, tx, in.Epoch); err != nil {
		return ledgerRow{}, false, err
	}
	if err := s.admissionSession(ctx, tx, in.Session); err != nil {
		return ledgerRow{}, false, err
	}
	old, err := scanLedger(tx.QueryRowContext(ctx, `SELECT `+ledgerColumns+` FROM admissions WHERE principal_id = ? AND session_id = ?
		AND request_id = ?`, string(in.Principal), in.Session, in.Request).Scan)
	switch {
	case err == nil:
		if old.Digest != digest {
			return ledgerRow{}, false, authority.AdmittedConflict()
		}
		if in.Replaces != "" {
			key, err := replacementKey(in.Principal, in.Session, in.Request)
			if err != nil {
				return ledgerRow{}, false, err
			}
			if err := checkReplaced(ctx, tx, in.Replaces, key); err != nil {
				return ledgerRow{}, false, err
			}
		}
		return old, false, nil
	case !errors.Is(err, sql.ErrNoRows):
		return ledgerRow{}, false, err
	}
	// The queue cap is enforced even behind an unknown turn, since queued inputs drain once resolved.
	var queued int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM admissions WHERE session_id = ? AND status = 'queued'`, in.Session).
		Scan(&queued); err != nil {
		return ledgerRow{}, false, err
	}
	if queued >= authority.QueueMax {
		return ledgerRow{}, false, fault.Refuse(fault.ReasonQueueFull, "session_id",
			"session already has "+strconv.Itoa(authority.QueueMax)+" queued inputs")
	}
	if err := in.Gate.Raise(); err != nil {
		return ledgerRow{}, false, err
	}
	if extras != nil {
		if err := extras(tx); err != nil {
			return ledgerRow{}, false, err
		}
	}
	walked, err := json.Marshal([]string{in.Session})
	if err != nil {
		return ledgerRow{}, false, err
	}
	id := strs.Random(16)
	if _, err := tx.ExecContext(ctx, `INSERT INTO admissions (admission_id, request_id, principal_id, session_id, lineage_json, payload_json,
		payload_digest, intent, status, owner_epoch, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'queued', ?, ?)`, id, in.Request,
		string(in.Principal), in.Session, string(walked), payload, digest, string(in.Intended()), int64(in.Epoch), now()); err != nil {
		return ledgerRow{}, false, err
	}
	row, err := admissionRow(ctx, tx, id)
	return row, err == nil, err
}

// storedPayload decodes a stored JSON payload string, failing with storage_unavailable if invalid.
func storedPayload(text string) (*jsonx.Object, error) {
	value, err := jsonx.DecodeLoose([]byte(text))
	object, ok := value.(*jsonx.Object)
	if err != nil || !ok {
		return nil, fault.Refuse(fault.ReasonStorageUnavailable, "payload_json", "stored input payload is not a JSON object")
	}
	return object, nil
}

// admissionSession verifies that session exists (not_found otherwise) and passes ownership checks.
func (s *store) admissionSession(ctx context.Context, tx *sql.Tx, session string) error {
	if _, _, err := runtimeOf(ctx, tx, session); err != nil {
		return err
	}
	return s.check(ctx, tx, session, false)
}

// workerStates returns distinct active/unknown worker execution statuses across ids.
// Passing ids as a JSON array preserves a constant query shape regardless of session count.
func workerStates(ctx context.Context, q querier, ids []string) (map[string]bool, error) {
	listed, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT status FROM worker_executions WHERE session_id IN (SELECT value FROM json_each(?))
		AND status IN ('registered', 'running', 'unknown')`, string(listed))
	if err != nil {
		return nil, err
	}
	found, err := collect(rows)
	if err != nil {
		return nil, err
	}
	states := make(map[string]bool, len(found))
	for _, status := range found {
		states[status] = true
	}
	return states, nil
}

// physicalTarget resolves the current target session for a local conversation via its stored receipt
// (validated by validTip), falling back to session if unreceipted.
func physicalTarget(ctx context.Context, q querier, session string) (string, error) {
	receipt, found, err := storedReceipt(ctx, q, session)
	if err != nil || !found {
		return session, err
	}
	return validTip(ctx, q, receipt)
}

// Claim starts the oldest queued admission for session under a new turn generation and caller epoch,
// unless blocked by an active/unknown turn or worker, or queue head moved from head.
func (l ledger) Claim(ctx context.Context, epoch authority.Epoch, session string, gate authority.Gate,
	head authority.QueueHead) (*authority.ClaimedAdmission, bool, error) {
	s := l.s
	var claimed *authority.ClaimedAdmission
	var moved bool
	err := s.write(ctx, func(tx *sql.Tx) error {
		var err error
		claimed, moved, err = s.claimIn(ctx, tx, epoch, session, gate, head)
		return err
	})
	if err != nil {
		return nil, false, typed(err, session)
	}
	if claimed != nil {
		s.changed(session)
	}
	return claimed, moved, nil
}

// claimIn executes Claim inside an existing transaction so turn claims can reserve executions atomically.
// Callers wrap returned errors with typed(err, session).
func (s *store) claimIn(ctx context.Context, tx *sql.Tx, epoch authority.Epoch, session string, gate authority.Gate,
	head authority.QueueHead) (*authority.ClaimedAdmission, bool, error) {
	if err := s.fence(ctx, tx, epoch); err != nil {
		return nil, false, err
	}
	if err := gate.Raise(); err != nil {
		return nil, false, err
	}
	if err := s.admissionSession(ctx, tx, session); err != nil {
		return nil, false, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT status FROM admissions WHERE session_id = ? AND status IN ('started', 'unknown')`, session)
	if err != nil {
		return nil, false, err
	}
	blocked, err := collect(rows)
	if err != nil {
		return nil, false, err
	}
	if slices.Contains(blocked, string(authority.AdmissionUnknown)) {
		return nil, false, fault.Refuse(fault.ReasonUnknownExecution, "session_id", "session has an interrupted turn awaiting resolution")
	}
	states, err := liveWorkers(ctx, tx, session)
	if err != nil {
		return nil, false, err
	}
	if states["unknown"] {
		return nil, false, fault.Refuse(fault.ReasonUnknownExecution, "session_id", "conversation has interrupted work awaiting resolution")
	}
	if len(blocked) > 0 || len(states) > 0 {
		return nil, false, nil
	}
	front, err := scanLedger(tx.QueryRowContext(ctx, `SELECT `+ledgerColumns+` FROM admissions WHERE session_id = ? AND status = 'queued'
		ORDER BY seq LIMIT 1`, session).Scan)
	empty := errors.Is(err, sql.ErrNoRows)
	if err != nil && !empty {
		return nil, false, err
	}
	if head.Moved(front.ID) {
		return nil, true, nil
	}
	if empty {
		return nil, false, nil
	}
	_, current, err := runtimeOf(ctx, tx, session)
	if err != nil {
		return nil, false, err
	}
	generation := current + 1
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET runtime_generation = ? WHERE id = ?`, int64(generation), session); err != nil {
		return nil, false, err
	}
	started, err := tx.ExecContext(ctx, `UPDATE admissions SET status = 'started', owner_epoch = ?, generation = ?, started_at = ?,
		attempts = attempts + 1 WHERE admission_id = ? AND status = 'queued'`, int64(epoch), int64(generation), now(), front.ID)
	if err != nil {
		return nil, false, err
	}
	switch n, err := started.RowsAffected(); {
	case err != nil:
		return nil, false, err
	case n != 1:
		return nil, false, fault.Refuse(fault.ReasonStaleGeneration, "admission_id", "input left the queue during claim")
	}
	row, err := admissionRow(ctx, tx, front.ID)
	if err != nil {
		return nil, false, err
	}
	admission, err := row.admission()
	if err != nil {
		return nil, false, err
	}
	// Message IDs increase monotonically across sessions, so messages above mark belong to this turn.
	var mark int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM messages`).Scan(&mark); err != nil {
		return nil, false, err
	}
	return &authority.ClaimedAdmission{Admission: admission, TranscriptMark: mark, QueuedEpoch: authority.Epoch(front.Epoch.Int64)}, false, nil
}

// ReturnClaim reverts an unstarted claim back to queued status and restores the prior turn generation.
func (l ledger) ReturnClaim(ctx context.Context, fence authority.Fence, admission string, queued authority.Epoch) (authority.Admission, error) {
	s := l.s
	var row ledgerRow
	var returned bool
	err := s.write(ctx, func(tx *sql.Tx) error {
		returned = false
		if err := s.fence(ctx, tx, fence.Epoch); err != nil {
			return err
		}
		var err error
		if row, err = admissionRow(ctx, tx, admission); err != nil {
			return err
		}
		if row.Status == string(authority.AdmissionQueued) && !row.Generation.Valid {
			return nil
		}
		stale := fault.Refuse(fault.ReasonStaleGeneration, "generation", "claim to return is no longer the active turn in this process")
		if row.Status != string(authority.AdmissionStarted) || !fencedBy(row, fence) {
			return stale
		}
		if err := s.admissionSession(ctx, tx, row.Session); err != nil {
			return err
		}
		_, current, err := runtimeOf(ctx, tx, row.Session)
		if err != nil {
			return err
		}
		if current != fence.Generation {
			return stale
		}
		last, err := lastOf(row)
		if err != nil {
			return err
		}
		var bound int
		if err := tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM worker_executions WHERE session_id IN (?, ?) AND owner_epoch = ? AND generation = ?)
			+ (SELECT COUNT(*) FROM admissions WHERE session_id = ? AND status = 'terminal' AND outcome = ? AND owner_epoch = ? AND generation = ?)`,
			row.Session, last, int64(fence.Epoch), int64(fence.Generation), row.Session, string(authority.OutcomeSteering), int64(fence.Epoch),
			int64(fence.Generation)).Scan(&bound); err != nil {
			return err
		}
		if bound > 0 {
			return stale
		}
		var owner any
		if queued != 0 {
			owner = int64(queued)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE admissions SET status = 'queued', owner_epoch = ?, generation = NULL, started_at = NULL,
			attempts = MAX(attempts - 1, 0) WHERE admission_id = ? AND status = 'started'`, owner, admission); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET runtime_generation = ? WHERE id = ?`, int64(fence.Generation)-1, row.Session); err != nil {
			return err
		}
		returned = true
		row, err = admissionRow(ctx, tx, admission)
		return err
	})
	if err != nil {
		return authority.Admission{}, typed(err, row.Session)
	}
	if returned {
		s.changed(row.Session)
	}
	return row.admission()
}

// fencedBy reports whether row is owned by fence.Epoch at fence.Generation.
func fencedBy(row ledgerRow, fence authority.Fence) bool {
	return row.Epoch.Valid && authority.Epoch(row.Epoch.Int64) == fence.Epoch && row.Generation.Valid &&
		authority.Generation(row.Generation.Int64) == fence.Generation
}

// lastOf returns the last session ID in row.lineage(), or row.Session if lineage is empty.
func lastOf(row ledgerRow) (string, error) {
	lineage, err := row.lineage()
	if err != nil || len(lineage) == 0 {
		return row.Session, err
	}
	return lineage[len(lineage)-1], nil
}

// Settle finalizes a started turn, retiring its workers, writing any boundary notice, saving its
// compacted result, and settling steering transfers in one transaction.
func (l ledger) Settle(ctx context.Context, fence authority.Fence, admission string, outcome authority.AdmissionOutcome, result any,
	transfers map[string]bool, boundary *authority.TurnBoundary) (authority.Admission, error) {
	if err := outcome.CheckSettle(); err != nil {
		return authority.Admission{}, err
	}
	s := l.s
	var row ledgerRow
	var touched []string
	err := s.write(ctx, func(tx *sql.Tx) error {
		touched = nil
		if err := s.fence(ctx, tx, fence.Epoch); err != nil {
			return err
		}
		var err error
		if row, err = admissionRow(ctx, tx, admission); err != nil {
			return err
		}
		_, current, err := runtimeOf(ctx, tx, row.Session)
		if err != nil {
			return err
		}
		if row.Status != string(authority.AdmissionStarted) || !fencedBy(row, fence) || current != fence.Generation {
			return fault.Refuse(fault.ReasonStaleGeneration, "generation", "turn to settle is no longer the active turn in this process")
		}
		if err := s.check(ctx, tx, row.Session, false); err != nil {
			return err
		}
		if err := retireAdmissionWorkers(ctx, tx, row, fence.Epoch); err != nil {
			return err
		}
		touched = append(touched, row.Session)
		if boundary != nil {
			target, err := ledgerBoundary(ctx, tx, row, cmp.Or(boundary.Notice, ledgerHedged), true, boundary.ReplaceAfter, boundary.Display)
			if err != nil {
				return err
			}
			touched = append(touched, target)
		}
		if result != nil {
			stored, err := ledgerResult(result, row.Payload)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE admissions SET result_json = ?, compacted = 0 WHERE admission_id = ?`, stored, admission); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE admissions SET status = 'terminal', outcome = ?, settled_at = ? WHERE admission_id = ?`,
			string(outcome), now(), admission); err != nil {
			return err
		}
		if err := settleSteerTransfers(ctx, tx, fence, transfers, outcome); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET runtime_revision = runtime_revision + 1 WHERE id = ?`, row.Session); err != nil {
			return err
		}
		row, err = admissionRow(ctx, tx, admission)
		return err
	})
	if err != nil {
		return authority.Admission{}, typed(err, row.Session)
	}
	s.changed(touched...)
	return row.admission()
}

// Cancel cancels a queued admission, returns terminal admissions unchanged, and refuses started, steering, or unknown rows.
func (l ledger) Cancel(ctx context.Context, epoch authority.Epoch, admission string) (authority.Admission, error) {
	s := l.s
	var row ledgerRow
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := s.fence(ctx, tx, epoch); err != nil {
			return err
		}
		var err error
		if row, err = admissionRow(ctx, tx, admission); err != nil {
			return err
		}
		switch {
		case row.Status == string(authority.AdmissionUnknown):
			return fault.Refuse(fault.ReasonUnknownExecution, "admission_id", "input turn was interrupted and awaits resolution")
		case row.Status == string(authority.AdmissionStarted) || row.Outcome == string(authority.OutcomeSteering):
			// Steering transfers resolve with the running turn, so they cannot be cancelled independently.
			return fault.Refuse(fault.ReasonStaleGeneration, "admission_id", "input already reached a running turn")
		case row.Status != string(authority.AdmissionQueued):
			return nil
		}
		if err := s.admissionSession(ctx, tx, row.Session); err != nil {
			return err
		}
		if err := cancelQueued(ctx, tx, admission); err != nil {
			return err
		}
		row, err = admissionRow(ctx, tx, admission)
		return err
	})
	if err != nil {
		return authority.Admission{}, typed(err, row.Session)
	}
	return row.admission()
}

// Steer binds a queued input to the session's active turn until turn settlement decides its outcome.
func (l ledger) Steer(ctx context.Context, fence authority.Fence, admission string) (authority.Admission, bool, error) {
	s := l.s
	var row ledgerRow
	var passed bool
	err := s.write(ctx, func(tx *sql.Tx) error {
		passed = false
		if err := s.fence(ctx, tx, fence.Epoch); err != nil {
			return err
		}
		var err error
		if row, err = admissionRow(ctx, tx, admission); err != nil {
			return err
		}
		current, err := row.admission()
		if err != nil {
			return err
		}
		if current.SteerReplayed() {
			return nil
		}
		if row.Status != string(authority.AdmissionQueued) {
			return fault.Refuse(fault.ReasonAdmissionStarted, "admission_id", "input already left the queue")
		}
		var running int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM admissions WHERE session_id = ? AND status = 'started' AND owner_epoch = ?
			AND generation = ?`, row.Session, int64(fence.Epoch), int64(fence.Generation)).Scan(&running); err != nil {
			return err
		}
		if running == 0 {
			return fault.Refuse(fault.ReasonSessionIdle, "generation", "no active turn in this process is running on the session")
		}
		if err := s.admissionSession(ctx, tx, row.Session); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE admissions SET status = 'terminal', outcome = ?, owner_epoch = ?, generation = ?
			WHERE admission_id = ?`, string(authority.OutcomeSteering), int64(fence.Epoch), int64(fence.Generation), admission); err != nil {
			return err
		}
		passed = true
		row, err = admissionRow(ctx, tx, admission)
		return err
	})
	if err != nil {
		return authority.Admission{}, false, typed(err, row.Session)
	}
	answer, err := row.admission()
	return answer, passed, err
}

// RevertSteer returns a steering admission to its original queue position if it was not yet delivered.
func (l ledger) RevertSteer(ctx context.Context, fence authority.Fence, admission string) (bool, error) {
	s := l.s
	var moved bool
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := s.fence(ctx, tx, fence.Epoch); err != nil {
			return err
		}
		var err error
		moved, err = requeueTransfer(ctx, tx, admission, fence)
		return err
	})
	if err != nil {
		return false, typed(err, "")
	}
	return moved, nil
}

// RehomeQueued moves queued admissions from from to to matching principal prefix, preserving IDs,
// request IDs, and queue order. It is a no-op while from has an unknown admission.
func (l ledger) RehomeQueued(ctx context.Context, epoch authority.Epoch, from, to, prefix string) ([]string, error) {
	for _, given := range [][2]string{{"from", from}, {"to", to}, {"principal_prefix", prefix}} {
		if err := authority.Identity(given[0], given[1]); err != nil {
			return nil, err
		}
	}
	s := l.s
	var moved []string
	err := s.write(ctx, func(tx *sql.Tx) error {
		moved = nil
		if err := s.fence(ctx, tx, epoch); err != nil {
			return err
		}
		if err := s.admissionSession(ctx, tx, to); err != nil {
			return err
		}
		var err error
		moved, err = s.rehomeIn(ctx, tx, from, to, prefix)
		return err
	})
	if err != nil {
		return nil, typed(err, from)
	}
	if len(moved) > 0 {
		s.changed(from, to)
	}
	return moved, nil
}

// RetargetAutomation updates queued local_automation_v1 inputs on session from principals matching
// principal targeting a session in from to point at to, preserving IDs and queue order.
func (l ledger) RetargetAutomation(ctx context.Context, epoch authority.Epoch, session string, principal authority.Principal, from []string,
	to string) ([]string, error) {
	if err := authority.Identity("session_id", session); err != nil {
		return nil, err
	}
	if err := authority.Identity("principal_id", string(principal)); err != nil {
		return nil, err
	}
	if err := authority.Identity("new_target", to); err != nil {
		return nil, err
	}
	for _, target := range from {
		if err := authority.Identity("old_targets", target); err != nil {
			return nil, err
		}
	}
	s := l.s
	var moved []string
	err := s.write(ctx, func(tx *sql.Tx) error {
		moved = nil
		if err := s.fence(ctx, tx, epoch); err != nil {
			return err
		}
		if err := s.admissionSession(ctx, tx, to); err != nil {
			return err
		}
		if unknown, err := hasUnknown(ctx, tx, session); err != nil || unknown {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT `+ledgerColumns+` FROM admissions WHERE session_id = ? AND status = 'queued' AND principal_id = ?
			ORDER BY seq`, session, string(principal))
		if err != nil {
			return err
		}
		queued, err := scanLedgers(rows)
		if err != nil {
			return err
		}
		for _, row := range queued {
			payload, err := storedPayload(row.Payload)
			if err != nil {
				return err
			}
			automation, _ := payload.Value("local_automation_v1").(*jsonx.Object)
			target, _ := automation.Value("target").(string)
			if automation == nil || !slices.Contains(from, target) {
				continue
			}
			if len(moved) == 0 {
				if err := s.check(ctx, tx, session, false); err != nil {
					return err
				}
			}
			automation.Set("target", to)
			stored, err := authority.StoredObject(payload)
			if err != nil {
				return err
			}
			digest, err := authority.AdmissionDigest(session, stored, authority.AdmissionIntent(row.Intent))
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE admissions SET payload_json = ?, payload_digest = ? WHERE admission_id = ? AND status = 'queued'`,
				stored, digest, row.ID); err != nil {
				return err
			}
			moved = append(moved, row.ID)
		}
		if len(moved) == 0 {
			return nil
		}
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET runtime_revision = runtime_revision + 1 WHERE id = ?`, session)
		return err
	})
	if err != nil {
		return nil, typed(err, session)
	}
	if len(moved) > 0 {
		s.changed(session)
	}
	return moved, nil
}

// hasUnknown reports whether session has any admission in unknown status.
func hasUnknown(ctx context.Context, tx *sql.Tx, session string) (bool, error) {
	var unknown int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM admissions WHERE session_id = ? AND status = 'unknown'`, session).Scan(&unknown)
	return unknown > 0, err
}

// scanLedgers scans all rows returned by a ledgerColumns or tombstoneColumns query and closes rows.
func scanLedgers(rows *sql.Rows) ([]ledgerRow, error) {
	defer rows.Close()
	var out []ledgerRow
	for rows.Next() {
		row, err := scanLedger(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// Recover transitions started admissions and running workers from retired epochs to unknown status
// (ending child workers and interrupting steering transfers), returning the count of marked admissions.
func (l ledger) Recover(ctx context.Context, epoch authority.Epoch) (int, error) {
	s := l.s
	marked := 0
	err := s.write(ctx, func(tx *sql.Tx) error {
		marked = 0
		if err := s.fence(ctx, tx, epoch); err != nil {
			return err
		}
		// Find retired epochs with leftover work while leaving live epochs and the current epoch untouched.
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT owner_epoch FROM (SELECT owner_epoch FROM admissions WHERE status = 'started'
			UNION SELECT owner_epoch FROM admissions WHERE status = 'terminal' AND outcome = ?
			UNION SELECT owner_epoch FROM worker_executions WHERE status IN ('registered', 'running'))
			WHERE owner_epoch IS NOT NULL AND owner_epoch <> ? AND owner_epoch NOT IN (SELECT epoch FROM runtime_epochs WHERE retired_at IS NULL)
			ORDER BY owner_epoch`, string(authority.OutcomeSteering), int64(epoch))
		if err != nil {
			return err
		}
		var left []int64
		for rows.Next() {
			var e int64
			if err := rows.Scan(&e); err != nil {
				rows.Close()
				return err
			}
			left = append(left, e)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, e := range left {
			var started int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM admissions WHERE owner_epoch = ? AND status = 'started'`, e).Scan(&started); err != nil {
				return err
			}
			if err := settleEpoch(ctx, tx, e); err != nil {
				return err
			}
			marked += started
		}
		return nil
	})
	if err != nil {
		return 0, typed(err, "")
	}
	return marked, nil
}

// ResolveUnknown finalizes an unknown turn with a transcript boundary, committing captured when owned by epoch
// or resolving as interrupted otherwise.
func (l ledger) ResolveUnknown(ctx context.Context, epoch authority.Epoch, admission string, generation authority.Generation, notice string,
	captured *authority.CapturedResult) (authority.Admission, error) {
	s := l.s
	var row ledgerRow
	var touched []string
	err := s.write(ctx, func(tx *sql.Tx) error {
		touched = nil
		if err := s.fence(ctx, tx, epoch); err != nil {
			return err
		}
		var err error
		if row, err = admissionRow(ctx, tx, admission); err != nil {
			return err
		}
		at := row.Generation.Valid && authority.Generation(row.Generation.Int64) == generation
		if at && row.Status == string(authority.AdmissionTerminal) && (row.Outcome == string(authority.OutcomeInterrupted) || row.Result.Valid) {
			return nil
		}
		if !at || row.Status != string(authority.AdmissionUnknown) {
			return fault.Refuse(fault.ReasonStaleGeneration, "generation", "turn is not in unknown status at this generation")
		}
		if err := s.admissionSession(ctx, tx, row.Session); err != nil {
			return err
		}
		outcome := authority.OutcomeInterrupted
		committed := captured != nil && row.Epoch.Valid && authority.Epoch(row.Epoch.Int64) == epoch
		if committed {
			if err := captured.Check(); err != nil {
				return err
			}
			stored, err := ledgerResult(captured.Result, row.Payload)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE admissions SET result_json = ?, compacted = 0 WHERE admission_id = ?`, stored, admission); err != nil {
				return err
			}
			outcome = captured.Outcome
		}
		// A failure notice is omitted when committing a captured result.
		forced, text := notice != "" && !committed, ledgerHedged
		if forced {
			text = notice
		}
		target, err := ledgerBoundary(ctx, tx, row, text, forced, nil, nil)
		if err != nil {
			return err
		}
		touched = append(touched, row.Session)
		if target != "" {
			touched = append(touched, target)
		}
		if err := retireAdmissionWorkers(ctx, tx, row, authority.Epoch(row.Epoch.Int64)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE admissions SET status = 'terminal', outcome = ?, settled_at = ? WHERE admission_id = ?`,
			string(outcome), now(), admission); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET runtime_revision = runtime_revision + 1 WHERE id = ?`, row.Session); err != nil {
			return err
		}
		row, err = admissionRow(ctx, tx, admission)
		return err
	})
	if err != nil {
		return authority.Admission{}, typed(err, row.Session)
	}
	if len(touched) > 0 {
		s.changed(touched...)
	}
	return row.admission()
}

// Reclaim restarts an unknown turn under epoch and a new generation, terminating prior attempt executions
// and reserving a new compute execution.
func (l ledger) Reclaim(ctx context.Context, epoch authority.Epoch, admission string) (authority.Admission, authority.Fence, error) {
	s := l.s
	var row ledgerRow
	var fence authority.Fence
	var touched []string
	err := s.write(ctx, func(tx *sql.Tx) error {
		touched, fence = nil, authority.Fence{}
		if err := s.fence(ctx, tx, epoch); err != nil {
			return err
		}
		var err error
		if row, err = admissionRow(ctx, tx, admission); err != nil {
			return err
		}
		if err := s.admissionSession(ctx, tx, row.Session); err != nil {
			return err
		}
		if row.Status != string(authority.AdmissionUnknown) {
			return fault.Refuse(fault.ReasonStaleGeneration, "admission_id", "input is not an interrupted turn")
		}
		if owner := authority.Epoch(row.Epoch.Int64); owner != epoch {
			var retired sql.NullFloat64
			err := tx.QueryRowContext(ctx, `SELECT retired_at FROM runtime_epochs WHERE epoch = ?`, int64(owner)).Scan(&retired)
			switch {
			case err == nil && !retired.Valid:
				return fault.Refuse(fault.ReasonCoordinationRequired, "owner_epoch", "a running process owns the turn")
			case err != nil && !errors.Is(err, sql.ErrNoRows):
				return err
			}
		}
		// Match both the base execution ID and all attempt-suffixed IDs (#<attempt>).
		base := workers.AdmissionExecution(admission)
		own := `(execution_id = ? OR (execution_id >= ? AND execution_id < ?))`
		ownArgs := []any{base, base + ledgerAttempt, base + ledgerAttemptEnd}
		var others int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM admissions WHERE session_id = ? AND status = 'unknown' AND admission_id <> ?`,
			row.Session, admission).Scan(&others); err != nil {
			return err
		}
		if others > 0 {
			return fault.Refuse(fault.ReasonUnknownExecution, "session_id", "another turn in the session was interrupted and awaits resolution")
		}
		reach, err := runtimeLineage(ctx, tx, row.Session)
		if err != nil {
			return err
		}
		listed, err := idList(reach)
		if err != nil {
			return err
		}
		var unknown, live int
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(status = 'unknown'), 0), COALESCE(SUM(status IN ('registered', 'running')), 0)
			FROM worker_executions WHERE session_id IN (SELECT value FROM json_each(?)) AND status IN ('registered', 'running', 'unknown') AND NOT `+own,
			append([]any{listed}, ownArgs...)...).Scan(&unknown, &live); err != nil {
			return err
		}
		if unknown > 0 {
			return fault.Refuse(fault.ReasonUnknownExecution, "session_id", "other work in the conversation was interrupted and awaits resolution")
		}
		var running int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM admissions WHERE session_id = ? AND status = 'started'`, row.Session).
			Scan(&running); err != nil {
			return err
		}
		if running > 0 || live > 0 {
			return fault.Refuse(fault.ReasonSessionBusy, "session_id", "another turn in the conversation is running")
		}
		_, current, err := runtimeOf(ctx, tx, row.Session)
		if err != nil {
			return err
		}
		fence = authority.Fence{Epoch: epoch, Generation: current + 1}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET runtime_generation = ?, runtime_revision = runtime_revision + 1 WHERE id = ?`,
			int64(fence.Generation), row.Session); err != nil {
			return err
		}
		touched = append(touched, row.Session)
		// Terminate non-terminal executions from prior attempts so stale writes are rejected.
		rows, err := tx.QueryContext(ctx, `SELECT execution_id FROM worker_executions WHERE `+own+` AND status <> 'terminal'`, ownArgs...)
		if err != nil {
			return err
		}
		earlier, err := collect(rows)
		if err != nil {
			return err
		}
		for _, execution := range earlier {
			if err := endExecution(ctx, tx, execution); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE admissions SET status = 'started', owner_epoch = ?, generation = ?, started_at = ?,
			attempts = attempts + 1 WHERE admission_id = ? AND status = 'unknown'`, int64(epoch), int64(fence.Generation), now(), admission); err != nil {
			return err
		}
		// Route any reclaimed turn to the current physical session and append it to lineage.
		target, err := physicalTarget(ctx, tx, row.Session)
		if err != nil {
			return err
		}
		if target != row.Session {
			if err := s.admissionSession(ctx, tx, target); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET runtime_generation = ? WHERE id = ?`, int64(fence.Generation), target); err != nil {
				return err
			}
			if err := joinLineage(ctx, tx, row, target); err != nil {
				return err
			}
			touched = append(touched, target)
		}
		execution := base + ledgerAttempt + strconv.FormatInt(row.Attempts+1, 10)
		var taken int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM worker_executions WHERE execution_id = ?`, execution).Scan(&taken); err != nil {
			return err
		}
		if taken > 0 {
			return fault.Refuse(fault.ReasonAdmissionConflict, "execution_id", "execution already exists for this turn attempt")
		}
		// Generating an unrevealed secret digest prevents any other process from adopting the reclaimed turn.
		digest, err := workers.SecretDigest(strs.Random(32))
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status,
			adoption_digest) VALUES (?, ?, 'compute', ?, ?, 'registered', ?)`, execution, target, int64(epoch), int64(fence.Generation), digest); err != nil {
			return err
		}
		row, err = admissionRow(ctx, tx, admission)
		return err
	})
	if err != nil {
		return authority.Admission{}, authority.Fence{}, typed(err, row.Session)
	}
	s.changed(touched...)
	answer, err := row.admission()
	if err != nil {
		return authority.Admission{}, authority.Fence{}, err
	}
	return answer, fence, nil
}

// joinLineage appends session to row's lineage unless it is already the trailing element.
func joinLineage(ctx context.Context, tx *sql.Tx, row ledgerRow, session string) error {
	lineage, err := row.lineage()
	if err != nil {
		return err
	}
	if len(lineage) > 0 && lineage[len(lineage)-1] == session {
		return nil
	}
	data, err := json.Marshal(append(lineage, session))
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE admissions SET lineage_json = ? WHERE admission_id = ?`, string(data), row.ID)
	return err
}
