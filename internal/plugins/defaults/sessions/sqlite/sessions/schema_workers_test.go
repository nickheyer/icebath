package sessions

import "testing"

// An execution has one of the four kinds and statuses, its stream place never goes below zero, its receipts are numbered from one and
// each place answers once, and neither the execution nor its session is deleted while a row points at it. A takeover reads the live
// executions by epoch, and a check reads the executions for one session, each through its own index
func TestExecutionsAndReceiptsKeepTheirRules(t *testing.T) {
	t.Parallel()
	db := ledgerDB(t)
	ledgerSession(t, db, "s1")
	register := `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest, last_sequence)
		VALUES (?, ?, ?, 1, 1, ?, 'd', ?)`
	ledgerRun(t, db, register, "e1", "s1", "child", "running", 0)
	for _, kind := range []string{"cron", "compute", "kanban"} {
		ledgerRun(t, db, register, "e-"+kind, "s1", kind, "terminal", 3)
	}
	ledgerRefuses(t, db, "CHECK constraint failed", register, "e2", "s1", "thread", "running", 0)
	ledgerRefuses(t, db, "CHECK constraint failed", register, "e2", "s1", "cron", "paused", 0)
	ledgerRefuses(t, db, "CHECK constraint failed", register, "e2", "s1", "cron", "registered", -1)
	ledgerRefuses(t, db, "FOREIGN KEY constraint failed", register, "e2", "gone", "cron", "registered", 0)
	receipt := `INSERT INTO worker_receipts (execution_id, sequence, payload_digest, result_json) VALUES (?, ?, 'd', '{}')`
	ledgerRun(t, db, receipt, "e1", 1)
	ledgerRefuses(t, db, "UNIQUE constraint failed", receipt, "e1", 1)
	ledgerRefuses(t, db, "CHECK constraint failed", receipt, "e1", 0)
	ledgerRefuses(t, db, "FOREIGN KEY constraint failed", receipt, "e9", 1)
	ledgerRefuses(t, db, "FOREIGN KEY constraint failed", `DELETE FROM worker_executions WHERE execution_id = 'e1'`)
	ledgerRefuses(t, db, "FOREIGN KEY constraint failed", `DELETE FROM sessions WHERE id = 's1'`)
	ledgerPlan(t, db, "idx_worker_executions_epoch",
		`SELECT execution_id FROM worker_executions WHERE owner_epoch = 1 AND status IN ('registered', 'running')`)
	ledgerPlan(t, db, "idx_worker_executions_session_status",
		`SELECT execution_id FROM worker_executions WHERE session_id = 's1' AND status = 'unknown'`)
	ledgerRun(t, db, `DELETE FROM worker_receipts`)
	ledgerRun(t, db, `DELETE FROM worker_executions`)
	ledgerRun(t, db, `DELETE FROM sessions WHERE id = 's1'`)
}
