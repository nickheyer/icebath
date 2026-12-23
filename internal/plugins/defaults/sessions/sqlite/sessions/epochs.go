package sessions

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
)

// retiredReceipt replaces read receipt payloads once their execution finishes while retaining the input digest for duplicate detection.
const retiredReceipt = `{"retired":true}`

// epochs manages process runtime epochs on the store database.
type epochs struct{ s *store }

// BeginEpoch allocates a monotonically increasing epoch for this process, retiring its previous epoch and any ended processes' epochs.
// Validates instance ID and requires an active process key (ErrNoProcess).
func (e epochs) BeginEpoch(ctx context.Context, instance string) (authority.Epoch, error) {
	s := e.s
	if err := authority.Identity("instance_id", instance); err != nil {
		return 0, err
	}
	self := s.self()
	if self == "" {
		return 0, sessions.ErrNoProcess
	}
	ended, err := s.endedEpochs(ctx)
	if err != nil {
		return 0, err
	}
	var epoch authority.Epoch
	var released []string
	err = s.write(ctx, func(tx *sql.Tx) error {
		var err error
		if released, err = s.takeoverEach(ctx, tx, ended); err != nil {
			return err
		}
		// Retire this process's previous epoch while keeping its sessions and locks.
		var earlier int64
		switch err := tx.QueryRowContext(ctx, `SELECT epoch FROM runtime_epochs WHERE holder = ? AND retired_at IS NULL`, self).Scan(&earlier); {
		case err == nil:
			if err := s.takeover(ctx, tx, earlier, self); err != nil {
				return err
			}
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		began, err := tx.ExecContext(ctx, `INSERT INTO runtime_epochs (holder, instance, began_at) VALUES (?, ?, ?)`, self, instance, now())
		if err != nil {
			return err
		}
		number, err := began.LastInsertId()
		epoch = authority.Epoch(number)
		return err
	})
	if err != nil {
		return 0, err
	}
	if len(released) > 0 {
		s.changed(released...)
	}
	return epoch, nil
}

// CurrentEpoch returns this process's active epoch, or false if unset, superseded, or missing a process key.
func (e epochs) CurrentEpoch(ctx context.Context) (authority.Epoch, bool, error) {
	self := e.s.self()
	if self == "" {
		return 0, false, nil
	}
	db, done, err := e.s.read(ctx)
	if err != nil {
		return 0, false, err
	}
	defer done()
	var epoch int64
	err = db.QueryRowContext(ctx, `SELECT epoch FROM runtime_epochs WHERE holder = ? AND retired_at IS NULL`, self).Scan(&epoch)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return 0, false, nil
	case err != nil:
		return 0, false, err
	}
	return authority.Epoch(epoch), true, nil
}

// heldEpoch pairs an active epoch with its owning process key.
type heldEpoch struct {
	epoch  int64
	holder string
}

// endedEpochs finds live epochs belonging to dead processes before opening a write lock so lock-file checks do not run under contention.
func (s *store) endedEpochs(ctx context.Context) ([]heldEpoch, error) {
	live, err := s.liveEpochs(ctx)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(live, func(h heldEpoch) bool { return s.alive(h.holder) }), nil
}

// liveEpochs returns active epochs belonging to processes other than this one.
func (s *store) liveEpochs(ctx context.Context) ([]heldEpoch, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT epoch, holder FROM runtime_epochs WHERE retired_at IS NULL AND holder <> ?`, s.self())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var live []heldEpoch
	for rows.Next() {
		var h heldEpoch
		if err := rows.Scan(&h.epoch, &h.holder); err != nil {
			return nil, err
		}
		live = append(live, h)
	}
	return live, rows.Err()
}

// takeOverEnded atomically takes over all active epochs of terminated processes during housekeeping ticks.
func (s *store) takeOverEnded(ctx context.Context) error {
	ended, err := s.endedEpochs(ctx)
	if err != nil || len(ended) == 0 {
		return err
	}
	var released []string
	err = s.write(ctx, func(tx *sql.Tx) error {
		var err error
		released, err = s.takeoverEach(ctx, tx, ended)
		return err
	})
	if err == nil && len(released) > 0 {
		s.changed(released...)
	}
	return err
}

// takeoverEach retires each ended epoch within the transaction and returns all newly released session IDs.
func (s *store) takeoverEach(ctx context.Context, tx *sql.Tx, ended []heldEpoch) ([]string, error) {
	var released []string
	for _, h := range ended {
		rows, err := tx.QueryContext(ctx, `SELECT id FROM sessions WHERE owner = ?`, h.holder)
		if err != nil {
			return nil, err
		}
		owned, err := collect(rows)
		if err != nil {
			return nil, err
		}
		if err := s.takeover(ctx, tx, h.epoch, h.holder); err != nil {
			return nil, err
		}
		released = append(released, owned...)
	}
	return released, nil
}

// takeoverHolder retires the active epoch for a dead session owner during ownership verification.
func (s *store) takeoverHolder(ctx context.Context, tx *sql.Tx, holder string) error {
	if holder == "" || holder == s.self() {
		return nil
	}
	var epoch int64
	err := tx.QueryRowContext(ctx, `SELECT epoch FROM runtime_epochs WHERE holder = ? AND retired_at IS NULL`, holder).Scan(&epoch)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return err
	}
	return s.takeover(ctx, tx, epoch, holder)
}

// takeover retires a process's active epoch and settles its executions, admissions, locks, leases, delivery claims, and owned sessions.
// Running delegation units, subagents, and delivery obligations remain for startup recovery; local sessions and locks persist across self-takeover.
func (s *store) takeover(ctx context.Context, tx *sql.Tx, epoch int64, holder string) error {
	at := now()
	retired, err := tx.ExecContext(ctx, `UPDATE runtime_epochs SET retired_at = ? WHERE epoch = ? AND holder = ? AND retired_at IS NULL`,
		at, epoch, holder)
	if err != nil {
		return err
	}
	if n, err := retired.RowsAffected(); err != nil || n == 0 {
		return err
	}
	if err := settleEpoch(ctx, tx, epoch); err != nil {
		return err
	}
	if holder == s.self() {
		return nil
	}
	held, args := heldBy("holder", holder)
	for _, table := range []string{"compression_locks", "session_turn_leases"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE `+held, args...); err != nil {
			return err
		}
	}
	claimed, claim := heldBy("delivery_claim", holder)
	if _, err := tx.ExecContext(ctx, `UPDATE async_delegations SET delivery_state = CASE WHEN delivery_attempts >= ? THEN 'dropped'
		ELSE delivery_state END, delivery_claim = NULL, delivery_claimed_at = NULL, updated_at = ? WHERE delivery_state = 'pending' AND `+claimed,
		append([]any{authority.DelegationMaxDeliveries, at}, claim...)...); err != nil {
		return err
	}
	return releaseAll(ctx, tx, holder)
}

// settleEpoch finalizes executions, marks started admissions unknown, and interrupts passed steering inputs for a retired epoch.
func settleEpoch(ctx context.Context, tx *sql.Tx, epoch int64) error {
	if err := endExecutions(ctx, tx, epoch); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE admissions SET status = 'unknown' WHERE owner_epoch = ? AND status = 'started'`, epoch); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE admissions SET outcome = ?, settled_at = ? WHERE owner_epoch = ? AND status = 'terminal' AND outcome = ?`,
		string(authority.OutcomeInterrupted), now(), epoch, string(authority.OutcomeSteering))
	return err
}

// heldBy matches holder columns containing either exact key or key:<suffix> (process keys never contain colons).
func heldBy(column, key string) (string, []any) {
	return "(" + column + " = ? OR substr(" + column + ", 1, ?) = ?)", []any{key, len(key) + 1, key + ":"}
}

// endExecutions marks child/turn executions terminal (with compacted read receipts) and remaining registered/running ones unknown.
func endExecutions(ctx context.Context, tx *sql.Tx, epoch int64) error {
	rows, err := tx.QueryContext(ctx, `SELECT execution_id, kind FROM worker_executions WHERE owner_epoch = ? AND status IN ('registered', 'running')
		ORDER BY execution_id`, epoch)
	if err != nil {
		return err
	}
	type live struct{ id, kind string }
	var found []live
	for rows.Next() {
		var l live
		if err := rows.Scan(&l.id, &l.kind); err != nil {
			rows.Close()
			return err
		}
		found = append(found, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, l := range found {
		if l.kind == "child" || strings.HasPrefix(l.id, workers.TurnPrefix) {
			if err := endExecution(ctx, tx, l.id); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE worker_executions SET status = 'unknown' WHERE execution_id = ? AND status IN ('registered', 'running')`,
			l.id); err != nil {
			return err
		}
	}
	return nil
}

// endExecution transitions execution and its descendants to terminal while compacting their read receipts.
func endExecution(ctx context.Context, tx *sql.Tx, execution string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE worker_executions SET status = 'terminal' WHERE execution_id = ?`, execution); err != nil {
		return err
	}
	return compactTerminal(ctx, tx, execution)
}

// compactTerminal terminates active descendants and shrinks read receipts to retiredReceipt for id and its descendants.
func compactTerminal(ctx context.Context, tx *sql.Tx, execution string) error {
	low, high := workers.Descendants(execution)
	rows, err := tx.QueryContext(ctx, `SELECT execution_id FROM worker_executions WHERE execution_id >= ? AND execution_id < ? AND status <> 'terminal'`,
		low, high)
	if err != nil {
		return err
	}
	children, err := collect(rows)
	if err != nil {
		return err
	}
	for _, child := range children {
		if _, err := tx.ExecContext(ctx, `UPDATE worker_executions SET status = 'terminal' WHERE execution_id = ?`, child); err != nil {
			return err
		}
		if err := compactReceipts(ctx, tx, child); err != nil {
			return err
		}
	}
	return compactReceipts(ctx, tx, execution)
}

// compactReceipts replaces read-receipt result payloads with retiredReceipt while leaving mutation receipts intact for idempotency.
func compactReceipts(ctx context.Context, tx *sql.Tx, execution string) error {
	_, err := tx.ExecContext(ctx, `UPDATE worker_receipts SET result_json = ? WHERE execution_id = ? AND json_valid(result_json)
		AND (json_type(result_json, '$.messages') IS NOT NULL OR json_type(result_json, '$.session') IS NOT NULL)`, retiredReceipt, execution)
	return err
}
