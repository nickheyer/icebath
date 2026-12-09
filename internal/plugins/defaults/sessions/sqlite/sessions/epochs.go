package sessions

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
)

// retiredReceipt is the result a read receipt keeps once its execution ended. The transcript or the session row it carried is of no use
// after the end, and the payload digest beside it stays, so a late duplicate with other content still conflicts
const retiredReceipt = `{"retired":true}`

// epochs is the facet that begins and reads the epoch of this process on the open store file
type epochs struct{ s *store }

// BeginEpoch begins a new epoch for this process on the open store file and returns its number, which no epoch had before, also after
// the reaper deleted retired epochs. In the same write it takes over every live epoch of a process that has ended, and the earlier epoch
// of this process, so a late write that carries one of those epochs is refused as stale_epoch. The epoch of another live process stays
// valid. An instance that is empty, not UTF-8 or longer than 1024 characters is refused as invalid_params for instance_id, and a process
// without a key in the process list gets sessions.ErrNoProcess.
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
		// The earlier epoch of this process ends with the new one: its turns can't write again, and its sessions stay with the process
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

// CurrentEpoch returns the live epoch of this process on the open store file, and false before the process began one, after another
// process took the epoch over, or when the process has no key in the process list.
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

// heldEpoch is a live epoch and the key of the process that began it
type heldEpoch struct {
	epoch  int64
	holder string
}

// endedEpochs returns the live epochs of the other processes that have ended. It runs before the write that takes them over, because the
// test whether a process still runs reads that process's lock file, and no file is read while the write lock is held. The write reads
// each epoch again, so an epoch another process took over in between is left alone
func (s *store) endedEpochs(ctx context.Context) ([]heldEpoch, error) {
	live, err := s.liveEpochs(ctx)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(live, func(h heldEpoch) bool { return s.alive(h.holder) }), nil
}

// liveEpochs returns the live epochs of the processes other than this one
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

// takeOverEnded takes over every live epoch of a process that has ended, in one write, and writes nothing while no such epoch is live.
// The housekeeping tick runs it, so the work of a process that ended is taken over even when no other process begins an epoch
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

// takeoverEach takes over each of the ended epochs inside the write, and returns the sessions their processes owned, which the takeovers
// released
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

// takeoverHolder takes over the live epoch of the dead process with the key, when the process has one. release runs it when check meets
// a session of a dead owner. The epoch of this process never ends here, only when the process begins its next one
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

// takeover retires the live epoch of the process with the key inside the write, and settles what the epoch left. It is the one routine
// every cluster uses to take over a process: BeginEpoch, release and the housekeeping tick call it, and no cluster reads runtime_epochs
// itself. When another process already retired the epoch, nothing more is written.
//
// What the epoch left: a child execution and an execution for a turn the process issued itself end, with their read receipts retired; any
// other registered or running execution becomes unknown, and so does every admission whose turn the epoch started, while queued
// admissions wait for whoever runs their session next; a queued admission passed to a turn of the epoch settles interrupted, because its
// text may have reached the agent. When the holder is another process, which has ended, the compression locks and turn leases it held are
// deleted, its delegation delivery claims are released, and the sessions it owned are released. Its delivery obligations stay for the boot
// sweep, and its running delegation units and subagents stay for the recovery that builds their endings from what they recorded. The
// sessions and the locks of this process stay with it when it takes over its own earlier epoch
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

// settleEpoch settles the work a retired epoch left, inside the write: its registered and running executions end (endExecutions), its
// started admissions become unknown, and the queued admissions passed to its turns settle interrupted and are never replayed, because
// their text may have reached the agent. Queued admissions wait for whoever runs their session next. A second run finds nothing left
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

// heldBy returns the condition that the holder column names the process with the key, with its arguments: the key alone, or the key, a
// colon and what the process holds the row for, which is the form of every lock, lease and claim holder. A process key has no colon
func heldBy(column, key string) (string, []any) {
	return "(" + column + " = ? OR substr(" + column + ", 1, ?) = ?)", []any{key, len(key) + 1, key + ":"}
}

// endExecutions ends the executions that a taken over epoch left registered or running. A child dies with the worker that reserved it,
// and a turn the process issued itself is issued again from its own record, so both become terminal with their read receipts retired.
// Every other execution becomes unknown, which blocks its session until the execution is adopted with its secret or discarded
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

// endExecution makes the execution terminal and retires what it leaves: its live descendants end with it, and the read receipts of each
// shrink to the retired marker
func endExecution(ctx context.Context, tx *sql.Tx, execution string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE worker_executions SET status = 'terminal' WHERE execution_id = ?`, execution); err != nil {
		return err
	}
	return compactTerminal(ctx, tx, execution)
}

// compactTerminal retires what an execution leaves when it becomes terminal. Every live descendant becomes terminal too, so a late write
// of a descendant is refused like any write after its end, and the read receipts of the execution and of each descendant shrink to the
// retired marker. Every transition of an execution to terminal runs it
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

// compactReceipts shrinks the read receipts of the ended execution to the retired marker: each receipt whose stored result carries a
// transcript or a session row. The receipts of changes keep their results, so a resent change is still answered the same
func compactReceipts(ctx context.Context, tx *sql.Tx, execution string) error {
	_, err := tx.ExecContext(ctx, `UPDATE worker_receipts SET result_json = ? WHERE execution_id = ? AND json_valid(result_json)
		AND (json_type(result_json, '$.messages') IS NOT NULL OR json_type(result_json, '$.session') IS NOT NULL)`, retiredReceipt, execution)
	return err
}
