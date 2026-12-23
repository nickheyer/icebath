package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// CarryQueued moves the specified queued admissions from session from to its successor to and updates gateway routing in one transaction.
func (l ledger) CarryQueued(ctx context.Context, epoch authority.Epoch, from, to string, admissions []string) ([]string, error) {
	for _, given := range [][2]string{{"from", from}, {"to", to}} {
		if err := authority.Identity(given[0], given[1]); err != nil {
			return nil, err
		}
	}
	for _, admission := range admissions {
		if err := authority.Identity("admission_id", admission); err != nil {
			return nil, err
		}
	}
	s := l.s
	var moved []string
	var routed bool
	err := s.write(ctx, func(tx *sql.Tx) error {
		moved, routed = nil, false
		if err := s.fence(ctx, tx, epoch); err != nil {
			return err
		}
		if err := s.admissionSession(ctx, tx, to); err != nil {
			return err
		}
		key, err := succeeds(ctx, tx, from, to)
		if err != nil {
			return err
		}
		if moved, err = s.carryIn(ctx, tx, from, to, admissions); err != nil {
			return err
		}
		routed, err = anyChanged(tx.ExecContext(ctx, `UPDATE gateway_routing SET entry_json = json_set(entry_json, '$.`+
			sessions.RouteSessionField+`', ?), updated_at = ? WHERE session_key = ? AND `+routeNamed+` = ? AND `+routeNamesText, to, now(), key,
			from))
		return err
	})
	if err != nil {
		return nil, typed(err, from)
	}
	if len(moved) > 0 || routed {
		s.changed(from, to)
	}
	return moved, nil
}

// succeeds verifies that to succeeds from on the same profile and session key and returns the shared session key,
// failing with admission_conflict otherwise.
func succeeds(ctx context.Context, tx *sql.Tx, from, to string) (string, error) {
	type chatOf struct {
		profile, key string
		started      float64
		ended        sql.NullFloat64
	}
	read := func(id string) (chatOf, error) {
		var c chatOf
		err := tx.QueryRowContext(ctx, `SELECT profile, COALESCE(session_key, ''), started_at, ended_at FROM sessions WHERE id = ?`, id).
			Scan(&c.profile, &c.key, &c.started, &c.ended)
		if errors.Is(err, sql.ErrNoRows) {
			return c, fault.Refuse(fault.ReasonNotFound, "session_id", "session not found")
		}
		return c, err
	}
	left, err := read(from)
	if err != nil {
		return "", err
	}
	next, err := read(to)
	if err != nil {
		return "", err
	}
	if from == to || left.key == "" || next.key != left.key || next.profile != left.profile || next.started < left.started || next.ended.Valid {
		return "", fault.Refuse(fault.ReasonAdmissionConflict, "to", "target session is not an active successor of source session")
	}
	return left.key, nil
}

// carryIn moves queued admissions from from to to within the caller's transaction (parallel to rehomeIn in compaction.go).
func (s *store) carryIn(ctx context.Context, tx *sql.Tx, from, to string, admissions []string) ([]string, error) {
	if len(admissions) == 0 {
		return nil, nil
	}
	if unknown, err := hasUnknown(ctx, tx, from); err != nil || unknown {
		return nil, err
	}
	listed, err := json.Marshal(admissions)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+ledgerColumns+` FROM admissions WHERE session_id = ? AND status = 'queued'
		AND admission_id IN (SELECT value FROM json_each(?)) ORDER BY seq`, from, string(listed))
	if err != nil {
		return nil, err
	}
	named, err := scanLedgers(rows)
	if err != nil {
		return nil, err
	}
	var queued []ledgerRow
	for _, row := range named {
		var held int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM admissions WHERE principal_id = ? AND session_id = ? AND request_id = ?`,
			string(row.Principal), to, row.Request).Scan(&held); err != nil {
			return nil, err
		}
		if held == 0 {
			queued = append(queued, row)
		}
	}
	if len(queued) == 0 {
		return nil, nil
	}
	if err := s.check(ctx, tx, from, false); err != nil {
		return nil, err
	}
	walked, err := json.Marshal([]string{to})
	if err != nil {
		return nil, err
	}
	moved := make([]string, 0, len(queued))
	for _, row := range queued {
		digest, err := authority.AdmissionDigest(to, row.Payload, authority.AdmissionIntent(row.Intent))
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE admissions SET session_id = ?, lineage_json = ?, payload_digest = ? WHERE admission_id = ?
			AND status = 'queued'`, to, string(walked), digest, row.ID); err != nil {
			return nil, err
		}
		moved = append(moved, row.ID)
	}
	for _, id := range []string{from, to} {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET runtime_revision = runtime_revision + 1 WHERE id = ?`, id); err != nil {
			return nil, err
		}
	}
	return moved, nil
}
