package sessions

import (
	"strconv"
	"testing"
)

// One process at a time locks a session for compression and leases a conversation for its turn, and expired locks and leases are found
// through their own indexes. A background delegation takes only the delivery protocol states, starts pending with an empty record and
// no delivery attempts, and the sweep after a process stops reads the running delegations through their own index. A resumable subagent
// takes only its own states
func TestCoordinationRowsKeepTheirRules(t *testing.T) {
	t.Parallel()
	db := ledgerDB(t)
	lock := `INSERT INTO compression_locks (session_id, holder, acquired_at, expires_at) VALUES ('s1', ?, 1, 2)`
	ledgerRun(t, db, lock, "p1:run")
	ledgerRefuses(t, db, "UNIQUE constraint failed", lock, "p2:run")
	lease := `INSERT INTO session_turn_leases (conversation_id, holder, acquired_at, expires_at) VALUES ('c1', ?, 1, 2)`
	ledgerRun(t, db, lease, "p1:turn")
	ledgerRefuses(t, db, "UNIQUE constraint failed", lease, "p2:turn")
	ledgerPlan(t, db, "idx_compression_locks_expires", `SELECT session_id FROM compression_locks WHERE expires_at < 5`)
	ledgerPlan(t, db, "idx_turn_leases_expires", `SELECT conversation_id FROM session_turn_leases WHERE expires_at < 5`)
	dispatch := `INSERT INTO async_delegations (delegation_id, profile, origin_session, state, dispatched_at, updated_at)
		VALUES (?, 'default', 's1', ?, 1, 1)`
	for i, state := range []string{"running", "stalling", "completed", "error", "failed", "failure", "timeout", "interrupted", "stalled",
		"unknown"} {
		ledgerRun(t, db, dispatch, "d"+strconv.Itoa(i), state)
	}
	ledgerRefuses(t, db, "CHECK constraint failed", dispatch, "dx", "paused")
	var delivery, record string
	var attempts int
	if err := db.QueryRowContext(t.Context(), `SELECT delivery_state, record_json, delivery_attempts FROM async_delegations
		WHERE delegation_id = 'd0'`).Scan(&delivery, &record, &attempts); err != nil {
		t.Fatal(err)
	}
	if delivery != "pending" || record != "{}" || attempts != 0 {
		t.Fatalf("a new delegation starts %s with the record %s after %d attempts", delivery, record, attempts)
	}
	ledgerRefuses(t, db, "CHECK constraint failed", `UPDATE async_delegations SET delivery_state = 'lost' WHERE delegation_id = 'd0'`)
	ledgerRefuses(t, db, "CHECK constraint failed", `UPDATE async_delegations SET delivery_attempts = -1 WHERE delegation_id = 'd0'`)
	for _, state := range []string{"delivered", "dropped"} {
		ledgerRun(t, db, `UPDATE async_delegations SET delivery_state = ? WHERE delegation_id = 'd0'`, state)
	}
	ledgerPlan(t, db, "idx_async_delegations_running", `SELECT delegation_id FROM async_delegations WHERE state = 'running'`)
	ledgerPlan(t, db, "idx_async_delegations_parent",
		`SELECT delegation_id FROM async_delegations WHERE parent_session_id = 's1' ORDER BY completed_at`)
	keep := `INSERT INTO resumable_subagents (subagent_id, profile, state, record_json, created_at, updated_at)
		VALUES (?, 'default', ?, '{}', 1, 1)`
	for i, state := range []string{"running", "claimed", "resumable", "completed", "stopped", "superseded", "expired"} {
		ledgerRun(t, db, keep, "u"+strconv.Itoa(i), state)
	}
	ledgerRefuses(t, db, "CHECK constraint failed", keep, "ux", "paused")
	ledgerPlan(t, db, "idx_subagents_pinned", `SELECT subagent_id FROM resumable_subagents WHERE pinned = 1 ORDER BY updated_at`)
}
