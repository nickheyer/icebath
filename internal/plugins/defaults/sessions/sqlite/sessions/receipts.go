package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// operation is one operation of a receipt stream. It runs inside the receipt transaction on the session the write addresses, with the
// payload read afresh from its canonical text on every attempt of the write, so row state a failed attempt stamped never reaches the next
// one. It writes through tx and never commits, and a refusal it returns rolls back everything the attempt wrote and leaves the sequence
// free. Its result is a value with the form of a JSON object, such as a map, a *jsonx.Object or a record with its own JSON form, which
// the receipt stores and answers every exact resend of the write with
type operation func(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error)

// receipt runs the operation name of ops with the payload as sent, as the write at at of a receipt stream, and answers the stored result.
// It is the one receipt transaction every receipted worker verb runs, so the order below is the order of every one of them.
//
// Before the store: a sequence below 1, an operation ops does not hold, and a payload that is not a JSON object, holds a value JSON has
// no form for or is longer than workers.MaxPayload bytes are invalid_params refusals. Then, in one write that waits on the write lock as
// long as a transcript write does: the epoch fence (stale_epoch); the assignment, which resolves an identical committed publication
// still addressed to the parent it left onto the current session of the execution, and refuses a missing execution as not_found, an
// execution of another session as permission_denied and a generation other than the execution's and the session's as stale_generation;
// an execution another epoch owns (stale_epoch), which only an adoption moves; a receipt already committed at the sequence, which answers
// its stored result without running anything when its digest is this one, refuses admission_conflict when it differs, refuses
// storage_unavailable when its stored answer is not JSON text, and refuses stale_generation when the execution ended and retired it; an
// execution that takes no new receipt (stale_generation); a sequence other than the last one plus 1 (invalid_params); the owner check of
// the session; then the operation. Its result, the receipt with the digest
// of the payload, the new last sequence and the status running, or terminal for execution.finish, commit together, and the revision of
// the addressed session moves by one when the operation changed a row, which execution.finish always counts as. A finish retires the
// live descendants of the execution and shrinks the read receipts of each. A replay and a first answer are the same bytes, and the
// sessions the write changed are told to the watchers of this process once it committed
func (s *store) receipt(ctx context.Context, at workers.Ident, name string, raw json.RawMessage,
	ops map[string]operation) (json.RawMessage, error) {
	if err := at.Check(); err != nil {
		return nil, err
	}
	run, ok := ops[name]
	if !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "operation", "the stream runs no operation of this name here")
	}
	encoded, digest, err := receiptDigest(at.Session, name, raw)
	if err != nil {
		return nil, err
	}
	var answer string
	var touched []string
	err = s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		answer, touched = "", nil
		if err := s.fence(ctx, tx, at.Epoch); err != nil {
			return err
		}
		row, err := receiptAssignment(ctx, tx, at, digest)
		if err != nil {
			return err
		}
		if row.Epoch != at.Epoch {
			return &fault.Stale{Kind: fault.StaleEpoch, Entity: "execution", ID: at.Execution, Field: "epoch",
				Detail: "another epoch owns the execution, and only an adoption moves it"}
		}
		var stored, result string
		switch err := tx.QueryRowContext(ctx, `SELECT payload_digest, result_json FROM worker_receipts WHERE execution_id = ? AND sequence = ?`,
			at.Execution, at.Sequence).Scan(&stored, &result); {
		case err == nil:
			switch {
			case stored != digest:
				return fault.Refuse(fault.ReasonAdmissionConflict, "sequence", "another payload was written at this place in the stream")
			case !json.Valid([]byte(result)):
				return fault.Refuse(fault.ReasonStorageUnavailable, "result_json", "the stored answer at this place in the stream is not JSON text")
			case isRetired(result):
				return fault.Refuse(fault.ReasonStaleGeneration, "sequence", "the execution ended and retired the receipt of this read")
			}
			answer = result
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if !workers.Status(row.Status).Writable() {
			return fault.Refuse(fault.ReasonStaleGeneration, "execution_id", "the execution takes no more writes")
		}
		if at.Sequence != row.Sequence+1 {
			return fault.Refuse(fault.ReasonInvalidParams, "sequence", "a receipt follows the last one of its stream by 1")
		}
		if err := s.check(ctx, tx, at.Session, false); err != nil {
			return err
		}
		seen, err := newestChange(ctx, tx)
		if err != nil {
			return err
		}
		before, err := totalChanges(ctx, tx)
		if err != nil {
			return err
		}
		value, err := jsonx.DecodeLoose([]byte(encoded))
		payload, object := value.(*jsonx.Object)
		if err != nil || !object {
			return fault.Refuse(fault.ReasonInvalidParams, "payload", "the payload is not a JSON object")
		}
		out, err := run(ctx, tx, at.Session, payload)
		if err != nil {
			return err
		}
		after, err := totalChanges(ctx, tx)
		if err != nil {
			return err
		}
		if answer, err = authority.StoredObject(out); err != nil {
			return err
		}
		finished := name == workers.OpFinish
		status := workers.StatusRunning
		if finished {
			status = workers.StatusTerminal
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO worker_receipts (execution_id, sequence, payload_digest, result_json) VALUES (?, ?, ?, ?)`,
			at.Execution, at.Sequence, digest, answer); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE worker_executions SET last_sequence = ?, status = ? WHERE execution_id = ?`, at.Sequence,
			string(status), at.Execution); err != nil {
			return err
		}
		// A read leaves the revision where it was, so a change a client built on what it read before is not refused for nothing
		if after != before || finished {
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET runtime_revision = runtime_revision + 1 WHERE id = ?`, at.Session); err != nil {
				return err
			}
		}
		if finished {
			if err := compactTerminal(ctx, tx, at.Execution); err != nil {
				return err
			}
		}
		touched, err = changedSince(ctx, tx, seen)
		return err
	})
	if err != nil {
		return nil, typed(err, at.Session)
	}
	if len(touched) > 0 {
		s.changed(touched...)
	}
	return json.RawMessage(answer), nil
}

// receiptDigest reads the payload of a write as sent and returns its canonical text, which the operation decodes afresh on every attempt,
// and the receipt digest of the operation on the session over it. A payload that is not JSON text, not an object, holds a value JSON has
// no form for or is longer than workers.MaxPayload bytes is an invalid_params refusal. A lone surrogate in the text stays a lone
// surrogate, so a split surrogate pair and its character are two payloads
func receiptDigest(session, operation string, raw json.RawMessage) (encoded, digest string, err error) {
	value, err := jsonx.DecodeLoose(raw)
	if err != nil {
		return "", "", fault.Refuse(fault.ReasonInvalidParams, "payload", "the payload is not JSON text")
	}
	if encoded, err = workers.Encode(value); err != nil {
		return "", "", err
	}
	if digest, err = workers.Digest(session, operation, encoded); err != nil {
		return "", "", err
	}
	return encoded, digest, nil
}

// receiptAssignment returns the execution a write at at runs against. Only an identical publication that already committed at the
// sequence and moved the execution away from at.Session resolves to the session the execution is on now: its resend, which the stream
// sends after an unknown outcome still addressed to the parent, then replays. Every other write is checked against at.Session, so a
// publication resent to the session it moved the execution to is checked like any other request there. The check refuses a missing
// execution as not_found, an execution of another session as permission_denied and a generation other than the execution's and the
// session's as stale_generation
func receiptAssignment(ctx context.Context, q querier, at workers.Ident, digest string) (executionRow, error) {
	var stored string
	var parent sql.NullString
	err := q.QueryRowContext(ctx, `SELECT payload_digest, CASE WHEN json_valid(result_json) AND json_type(result_json, `+assignmentParent+`) =
		'text' THEN json_extract(result_json, `+assignmentParent+`) END FROM worker_receipts WHERE execution_id = ? AND sequence = ?`,
		at.Execution, at.Sequence).Scan(&stored, &parent)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return executionRow{}, err
	case stored == digest && parent.Valid && parent.String == at.Session:
		var current string
		err := q.QueryRowContext(ctx, `SELECT session_id FROM worker_executions WHERE execution_id = ?`, at.Execution).Scan(&current)
		if err != nil {
			return executionRow{}, err
		}
		return workerAssignment(ctx, q, at.Execution, current, at.Generation)
	}
	return workerAssignment(ctx, q, at.Execution, at.Session, at.Generation)
}

// assignmentParent is the JSON path, quoted for SQL, of the session a publication receipt records that the execution left
const assignmentParent = `'$.` + workers.AssignmentKey + `.parent'`

// ClaimOrigin returns the session the claim of the execution is bound to: the parent that the publication receipt of the execution with
// the lowest sequence records, and session unchanged when no receipt of the execution records a move. It is one read that checks nothing,
// takes no epoch and writes nothing, so an unknown or empty execution id answers session, and after two publications the claim stays on
// the session the execution started on
func (e executions) ClaimOrigin(ctx context.Context, execution, session string) (string, error) {
	origin := session
	err := e.s.readRetrying(ctx, func(db *sql.DB) error {
		var parent string
		err := db.QueryRowContext(ctx, `SELECT parent FROM (SELECT sequence, CASE WHEN json_valid(result_json) THEN json_extract(result_json,
			`+assignmentParent+`) END AS parent FROM worker_receipts WHERE execution_id = ?) WHERE parent IS NOT NULL ORDER BY sequence LIMIT 1`,
			execution).Scan(&parent)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			origin = session
			return nil
		case err != nil:
			return err
		}
		origin = parent
		return nil
	})
	if err != nil {
		return "", err
	}
	return origin, nil
}

// PublicationTarget returns the session a write at at addresses, which the owner reads before it serves the write. An operation other
// than compression.publish answers at.Session without a read, and its payload is not read either. For a publication, operation and payload
// serve the digest alone, taken over the payload as sent: when the receipt at at.Sequence has that digest and records a move away from
// at.Session, the assignment check runs against the session the execution is on now, and otherwise against at.Session. The check refuses
// a missing execution as not_found, an execution of another session as permission_denied and a generation other than the execution's and
// the session's as stale_generation, in that order, and the session it passed is the answer. A payload that a receipt can't hold, a list
// or one past workers.MaxPayload, matches no receipt, so its request is checked against at.Session like any other. A payload that is not
// JSON text is an invalid_params refusal. The epoch of at is not read, nothing is written, and the reads see one view of the store
func (e executions) PublicationTarget(ctx context.Context, at workers.Ident, operation string, payload json.RawMessage) (string, error) {
	if operation != workers.OpCompressionPublish {
		return at.Session, nil
	}
	value, err := jsonx.DecodeLoose(payload)
	if err != nil {
		return "", fault.Refuse(fault.ReasonInvalidParams, "payload", "the payload is not JSON text")
	}
	digest, err := authority.Fingerprint(at.Session, map[string]any{"operation": operation, "payload": value})
	if err != nil {
		return "", err
	}
	var target string
	for range 2 {
		held, err := e.s.snapshot(ctx, func(q querier) error {
			row, err := receiptAssignment(ctx, q, at, digest)
			target = row.Session
			return err
		})
		if err != nil {
			return "", typed(err, at.Session)
		}
		if held {
			break
		}
	}
	return target, nil
}

// finishExecution is the operation execution.finish: it takes an empty payload, which anything else refuses as invalid_params, and
// answers {"status": "terminal"}. The receipt transaction makes the execution terminal with it, retires its live descendants, shrinks
// its read receipts and moves the revision of the session
func finishExecution(_ context.Context, _ *sql.Tx, _ string, payload *jsonx.Object) (any, error) {
	if payload.Len() != 0 {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "payload", "execution.finish takes an empty payload")
	}
	return map[string]any{"status": string(workers.StatusTerminal)}, nil
}

// newestChange returns the sequence number of the newest change the store recorded, 0 when it has none
func newestChange(ctx context.Context, tx *sql.Tx) (int64, error) {
	var seq int64
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM changes`).Scan(&seq)
	return seq, err
}

// changedSince returns the sessions whose changes the store recorded after the change with the sequence number, each once
func changedSince(ctx context.Context, tx *sql.Tx, seq int64) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT session_id FROM changes WHERE seq > ?`, seq)
	if err != nil {
		return nil, err
	}
	return collect(rows)
}
