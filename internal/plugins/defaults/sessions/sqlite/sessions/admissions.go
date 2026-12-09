package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The admission ledger of the store: every input sent to a session is one row of the admissions table, from its acceptance until past
// the end of its turn. Each verb below runs in one transaction of the store, its refusals are errors from package fault, and the shared
// steps it calls (the epoch fence, the row reads, the steering transfers, the replacement binding) are in authority.go. The extras of an
// admission, the boundary of a turn and the result codec are in admission_extras.go, the reads in admission_reads.go and the media
// verbs in admission_media.go

// ledger is the facet of the store that keeps the admission ledger, the authority.Admissions that Store.Ledger returns
type ledger struct{ s *store }

// earnsAdmissions gives the store the Admissions capability, because the ledger facet keeps every admission
func (*store) earnsAdmissions() {}

const (
	// ledgerAttempt joins the execution of an admission and the attempt that Reclaim reserved it for, and ledgerAttemptEnd is the
	// character after it, which bounds the ids of every attempt
	ledgerAttempt    = "#"
	ledgerAttemptEnd = "$"
)

// Admit admits one input and reports whether this call created its row. A deleted session answers from the retired copies, an exact
// retry answers its row, and a new input is queued at the end of the queue of the session after the queue cap, the gate and the extras of
// the input passed.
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
		// The member check of an attempt that rolled back ends before the next attempt takes it again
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

// admitIn admits the input inside the write, with its stored payload text and its digest from Input.Prepare, and reports whether it
// inserted the row. In this order: the epoch fence; the session; the row of the same sender, session and request id, which answers
// itself for the same digest, after the check of the binding of a replacement, and is refused with authority.AdmittedConflict for another
// digest; the queue cap; the gate; extras, the checks of the input that run before its insert; then the queued row, owned by the epoch,
// with the next sequence number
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
	// The cap holds also while the queue waits behind an unknown turn, which runs every input it accepted once the turn is resolved
	var queued int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM admissions WHERE session_id = ? AND status = 'queued'`, in.Session).
		Scan(&queued); err != nil {
		return ledgerRow{}, false, err
	}
	if queued >= authority.QueueMax {
		return ledgerRow{}, false, fault.Refuse(fault.ReasonQueueFull, "session_id",
			"the session already holds "+strconv.Itoa(authority.QueueMax)+" inputs waiting for their turns")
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

// storedPayload reads a stored payload text back as a JSON object, and refuses one that is not as storage_unavailable
func storedPayload(text string) (*jsonx.Object, error) {
	value, err := jsonx.DecodeLoose([]byte(text))
	object, ok := value.(*jsonx.Object)
	if err != nil || !ok {
		return nil, fault.Refuse(fault.ReasonStorageUnavailable, "payload_json", "the stored payload of an input is not a JSON object")
	}
	return object, nil
}

// admissionSession refuses a session the store does not have as not_found, and then runs check for a write to it, which refuses a session
// another live process runs
func (s *store) admissionSession(ctx context.Context, tx *sql.Tx, session string) error {
	if _, _, err := runtimeOf(ctx, tx, session); err != nil {
		return err
	}
	return s.check(ctx, tx, session, false)
}

// workerStates returns the statuses among registered, running and unknown that the executions on the sessions hold, each once. The ids
// go in as one JSON list, so any count of sessions needs one bound value and the lookup is one probe of the session and status index for
// each session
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

// physicalTarget returns the session the local conversation of the session routes to now: the tip of its receipt, once validTip
// (lineage_root.go) validated the receipt by the rule of ValidateLineage, and the session itself when it has no receipt. A receipt
// whose lineage does not validate is storage_unavailable
func physicalTarget(ctx context.Context, q querier, session string) (string, error) {
	receipt, found, err := storedReceipt(ctx, q, session)
	if err != nil || !found {
		return session, err
	}
	return validTip(ctx, q, receipt)
}

// Claim starts the row at the front of the queue of the session under a new generation and the epoch of the caller, unless a turn of
// the session or its lineage runs or is unknown, or the front of the queue moved away from head. The claim is claimIn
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

// claimIn is Claim inside a write that the caller runs, so the start of a turn claims its input and reserves its execution in one
// transaction (ClaimTurn, turns.go). It returns its refusals plain: the caller returns typed(err, session) from its verb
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
		return nil, false, fault.Refuse(fault.ReasonUnknownExecution, "session_id", "a turn of the session was cut short and waits to be resolved")
	}
	states, err := liveWorkers(ctx, tx, session)
	if err != nil {
		return nil, false, err
	}
	if states["unknown"] {
		return nil, false, fault.Refuse(fault.ReasonUnknownExecution, "session_id", "work of the conversation was cut short and waits to be resolved")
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
		return nil, false, fault.Refuse(fault.ReasonStaleGeneration, "admission_id", "the input left the queue during the claim")
	}
	row, err := admissionRow(ctx, tx, front.ID)
	if err != nil {
		return nil, false, err
	}
	admission, err := row.admission()
	if err != nil {
		return nil, false, err
	}
	// Message ids only grow across every session, so a message above the mark on the session was written by this turn
	var mark int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM messages`).Scan(&mark); err != nil {
		return nil, false, err
	}
	return &authority.ClaimedAdmission{Admission: admission, TranscriptMark: mark, QueuedEpoch: authority.Epoch(front.Epoch.Int64)}, false, nil
}

// ReturnClaim undoes a claim whose turn never started, so the row reads again as it did before the claim and the session goes back to
// the generation before it.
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
		stale := fault.Refuse(fault.ReasonStaleGeneration, "generation", "the claim to return is no longer the turn of this process")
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

// fencedBy reports whether the row is bound to the fence: owned by its epoch at its generation
func fencedBy(row ledgerRow, fence authority.Fence) bool {
	return row.Epoch.Valid && authority.Epoch(row.Epoch.Int64) == fence.Epoch && row.Generation.Valid &&
		authority.Generation(row.Generation.Int64) == fence.Generation
}

// lastOf returns the session the lineage of the row reached last, where a reset or a summary moved its turn, and the session of the row
// when its lineage is empty
func lastOf(row ledgerRow) (string, error) {
	lineage, err := row.lineage()
	if err != nil || len(lineage) == 0 {
		return row.Session, err
	}
	return lineage[len(lineage)-1], nil
}

// Settle ends a started turn with its outcome, in one write with the end of the executions of the turn, the boundary of the turn, its
// stored result and the settlement of each input passed to it.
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
			return fault.Refuse(fault.ReasonStaleGeneration, "generation", "the turn to settle is no longer the running turn of this process")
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

// Cancel withdraws a queued input. A terminal input answers unchanged, and a running, passed or unknown one is refused.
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
			return fault.Refuse(fault.ReasonUnknownExecution, "admission_id", "the turn of the input was cut short and waits to be resolved")
		case row.Status == string(authority.AdmissionStarted) || row.Outcome == string(authority.OutcomeSteering):
			// A passed input reads as the running turn it was passed to and settles with it, so it is no more cancellable than that turn
			return fault.Refuse(fault.ReasonStaleGeneration, "admission_id", "the input already reached a running turn")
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

// Steer passes a queued input to the running turn of its session, bound to that turn until its settlement decides the input.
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
			return fault.Refuse(fault.ReasonAdmissionStarted, "admission_id", "the input already left the queue")
		}
		var running int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM admissions WHERE session_id = ? AND status = 'started' AND owner_epoch = ?
			AND generation = ?`, row.Session, int64(fence.Epoch), int64(fence.Generation)).Scan(&running); err != nil {
			return err
		}
		if running == 0 {
			return fault.Refuse(fault.ReasonSessionIdle, "generation", "no turn of this process runs on the session to pass the input to")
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

// RevertSteer queues a passed input again at its place in the queue, when its text never reached the agent of the turn, and reports
// whether it did. It answers false once the settlement of the turn decided the input.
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

// RehomeQueued moves the queued inputs of the session from whose principal starts with prefix to the session to, keeping the id, the
// request id and the place in the queue of each, and returns the moved ids in queue order. Nothing moves while from has an unknown turn.
// The move is rehomeIn (compaction.go), which Continue also runs inside its own write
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

// RetargetAutomation points the queued automation inputs of the principal on the session whose local_automation_v1.target is one of
// from at to, keeping the id, the request id and the place in the queue of each, and returns the moved ids in queue order. Nothing moves
// while the session has an unknown turn.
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

// hasUnknown reports whether the session has an unknown input, which holds its queue where it is
func hasUnknown(ctx context.Context, tx *sql.Tx, session string) (bool, error) {
	var unknown int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM admissions WHERE session_id = ? AND status = 'unknown'`, session).Scan(&unknown)
	return unknown > 0, err
}

// scanLedgers reads every row that a query of ledgerColumns or tombstoneColumns selected, and closes the rows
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

// Recover takes over the work every epoch that is no longer live left: its child executions end, its other live executions become
// unknown, the inputs passed to its turns settle interrupted and its started inputs become unknown. It returns the count of inputs it
// marked unknown.
func (l ledger) Recover(ctx context.Context, epoch authority.Epoch) (int, error) {
	s := l.s
	marked := 0
	err := s.write(ctx, func(tx *sql.Tx) error {
		marked = 0
		if err := s.fence(ctx, tx, epoch); err != nil {
			return err
		}
		// The epochs with work left, which a takeover settles when it retires the epoch, so a normal call finds none. The work of the
		// caller and of every other live process stays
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

// ResolveUnknown ends an unknown turn for good with its boundary on the current transcript, with the result the owner captured when
// the owner epoch of the turn is the caller's and interrupted otherwise.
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
			return fault.Refuse(fault.ReasonStaleGeneration, "generation", "the turn is not unknown at this generation")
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
		// A notice says the turn was interrupted, so it never stands beside a captured result this resolution commits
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

// Reclaim starts an unknown turn again under the epoch of the caller and a new generation, for /continue and for the pick-up of a turn
// its process lost, and returns the row with the fence every write of the continued turn presents.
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
			return fault.Refuse(fault.ReasonStaleGeneration, "admission_id", "the input is not a turn that was cut short")
		}
		if owner := authority.Epoch(row.Epoch.Int64); owner != epoch {
			var retired sql.NullFloat64
			err := tx.QueryRowContext(ctx, `SELECT retired_at FROM runtime_epochs WHERE epoch = ?`, int64(owner)).Scan(&retired)
			switch {
			case err == nil && !retired.Valid:
				return fault.Refuse(fault.ReasonCoordinationRequired, "owner_epoch", "a running process owns the turn and decides about it")
			case err != nil && !errors.Is(err, sql.ErrNoRows):
				return err
			}
		}
		// The executions of the turn: the first, and one per attempt after it, whose ids sort between the separator and the character after it
		base := workers.AdmissionExecution(admission)
		own := `(execution_id = ? OR (execution_id >= ? AND execution_id < ?))`
		ownArgs := []any{base, base + ledgerAttempt, base + ledgerAttemptEnd}
		var others int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM admissions WHERE session_id = ? AND status = 'unknown' AND admission_id <> ?`,
			row.Session, admission).Scan(&others); err != nil {
			return err
		}
		if others > 0 {
			return fault.Refuse(fault.ReasonUnknownExecution, "session_id", "another turn of the session was cut short and waits to be resolved")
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
			return fault.Refuse(fault.ReasonUnknownExecution, "session_id", "other work of the conversation was cut short and waits to be resolved")
		}
		var running int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM admissions WHERE session_id = ? AND status = 'started'`, row.Session).
			Scan(&running); err != nil {
			return err
		}
		if running > 0 || live > 0 {
			return fault.Refuse(fault.ReasonSessionBusy, "session_id", "another turn of the conversation is running")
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
		// Every execution of an earlier attempt of the turn that has not ended ends now, so a late write of the dead turn is refused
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
		// The continued turn runs on the session its conversation routes to now, which takes the generation of the turn and joins its lineage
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
			return fault.Refuse(fault.ReasonAdmissionConflict, "execution_id", "an execution for this attempt of the turn already exists")
		}
		// No process holds the secret of the reserved execution, so no other process can adopt the continued turn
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

// joinLineage adds the session to the end of the lineage of the row when the lineage does not end with it already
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
