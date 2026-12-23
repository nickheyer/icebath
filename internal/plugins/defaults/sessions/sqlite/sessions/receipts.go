package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// operation executes a single receipt-stream command inside tx against session using a fresh decoded payload.
// Failed attempts roll back cleanly without leaving partial state, and returned JSON object values are cached for replays.
type operation func(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error)

// receipt runs operation name from ops idempotently within a worker receipt stream and returns the stored JSON result.
//
// Validation and transaction sequence:
//  1. Pre-transaction checks: positive sequence, known operation, valid JSON object payload <= workers.MaxPayload bytes.
//  2. Inside the lock: epoch fence, assignment check (resolving replayed publications via receipt lineage), execution epoch match,
//     idempotent replay / digest conflict / retired check at sequence, writable status, sequential order (last_sequence + 1), ownership.
//  3. Operation execution, receipt persistence, runtime_revision increment on mutation/finish, descendant cleanup on finish, and watcher notifications.
func (s *store) receipt(ctx context.Context, at workers.Ident, name string, raw json.RawMessage,
	ops map[string]operation) (json.RawMessage, error) {
	if err := at.Check(); err != nil {
		return nil, err
	}
	run, ok := ops[name]
	if !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "operation", "unsupported receipt stream operation")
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
				Detail: "another epoch owns the execution; adopt before writing"}
		}
		var stored, result string
		switch err := tx.QueryRowContext(ctx, `SELECT payload_digest, result_json FROM worker_receipts WHERE execution_id = ? AND sequence = ?`,
			at.Execution, at.Sequence).Scan(&stored, &result); {
		case err == nil:
			switch {
			case stored != digest:
				return fault.Refuse(fault.ReasonAdmissionConflict, "sequence", "a different payload was already written at this sequence")
			case !json.Valid([]byte(result)):
				return fault.Refuse(fault.ReasonStorageUnavailable, "result_json", "stored receipt result is not valid JSON")
			case isRetired(result):
				return fault.Refuse(fault.ReasonStaleGeneration, "sequence", "execution ended and retired this receipt")
			}
			answer = result
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if !workers.Status(row.Status).Writable() {
			return fault.Refuse(fault.ReasonStaleGeneration, "execution_id", "execution no longer accepts writes")
		}
		if at.Sequence != row.Sequence+1 {
			return fault.Refuse(fault.ReasonInvalidParams, "sequence", "sequence must follow last receipt by 1")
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
			return fault.Refuse(fault.ReasonInvalidParams, "payload", "payload must be a JSON object")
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
		// Leave runtime_revision unchanged for read-only operations so optimistic client writes are not invalidated.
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

// receiptDigest canonicalizes payload JSON and computes its operation digest while preserving lone surrogates.
func receiptDigest(session, operation string, raw json.RawMessage) (encoded, digest string, err error) {
	value, err := jsonx.DecodeLoose(raw)
	if err != nil {
		return "", "", fault.Refuse(fault.ReasonInvalidParams, "payload", "payload must be valid JSON")
	}
	if encoded, err = workers.Encode(value); err != nil {
		return "", "", err
	}
	if digest, err = workers.Digest(session, operation, encoded); err != nil {
		return "", "", err
	}
	return encoded, digest, nil
}

// receiptAssignment resolves the target session and execution row for a receipt write,
// routing replayed publication requests matching a committed assignment parent to the execution's current session.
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

// assignmentParent is the JSON SQL path extracting the source parent session from a publication receipt.
const assignmentParent = `'$.` + workers.AssignmentKey + `.parent'`

// ClaimOrigin returns the root session bound to an execution's claim (the parent recorded in its earliest
// publication receipt, or session unchanged if no publication moved it).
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

// PublicationTarget resolves the destination session before handling a write: non-publication operations return
// at.Session directly, while compression.publish retries redirect matching committed receipts to the current session.
func (e executions) PublicationTarget(ctx context.Context, at workers.Ident, operation string, payload json.RawMessage) (string, error) {
	if operation != workers.OpCompressionPublish {
		return at.Session, nil
	}
	value, err := jsonx.DecodeLoose(payload)
	if err != nil {
		return "", fault.Refuse(fault.ReasonInvalidParams, "payload", "payload must be valid JSON")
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

// finishExecution handles execution.finish, requiring an empty payload and returning terminal status.
func finishExecution(_ context.Context, _ *sql.Tx, _ string, payload *jsonx.Object) (any, error) {
	if payload.Len() != 0 {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "payload", "execution.finish requires an empty payload")
	}
	return map[string]any{"status": string(workers.StatusTerminal)}, nil
}

// newestChange returns the highest change sequence number in changes, or 0 if empty.
func newestChange(ctx context.Context, tx *sql.Tx) (int64, error) {
	var seq int64
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM changes`).Scan(&seq)
	return seq, err
}

// changedSince returns unique session IDs recorded in changes after seq.
func changedSince(ctx context.Context, tx *sql.Tx, seq int64) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT session_id FROM changes WHERE seq > ?`, seq)
	if err != nil {
		return nil, err
	}
	return collect(rows)
}
