package sessions

// workersSchema defines tables and indexes for worker executions and their idempotent write receipts.
// worker_executions records owning process epoch, fencing turn generation, adoption secret digest, and last sequence.
const workersSchema = `
CREATE TABLE IF NOT EXISTS worker_executions (
	execution_id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE RESTRICT,
	kind TEXT NOT NULL CHECK (kind IN ('cron', 'child', 'compute', 'kanban')),
	owner_epoch INTEGER NOT NULL,
	generation INTEGER NOT NULL,
	status TEXT NOT NULL CHECK (status IN ('registered', 'running', 'unknown', 'terminal')),
	adoption_digest TEXT NOT NULL,
	last_sequence INTEGER NOT NULL DEFAULT 0 CHECK (last_sequence >= 0)
);
` +
	// idx_worker_executions_session_status indexes executions per session by status for live-work checks.
	`CREATE INDEX IF NOT EXISTS idx_worker_executions_session_status ON worker_executions(session_id, status);
` +
	// idx_worker_executions_epoch indexes registered and running executions by owner_epoch for crash takeover.
	`CREATE INDEX IF NOT EXISTS idx_worker_executions_epoch ON worker_executions(owner_epoch) WHERE status IN ('registered', 'running');
` +
	// worker_receipts stores idempotent responses per (execution_id, sequence).
	`
CREATE TABLE IF NOT EXISTS worker_receipts (
	execution_id TEXT NOT NULL REFERENCES worker_executions(execution_id) ON DELETE RESTRICT,
	sequence INTEGER NOT NULL CHECK (sequence > 0),
	payload_digest TEXT NOT NULL,
	result_json TEXT NOT NULL,
	PRIMARY KEY (execution_id, sequence)
);
`
