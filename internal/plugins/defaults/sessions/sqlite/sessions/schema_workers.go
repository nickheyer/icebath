package sessions

// workersSchema makes the worker tables with their indexes: the executions that run agent work for sessions, and a receipt for every
// write that an execution made. worker_executions keeps, for each execution, the process epoch that owns it, the turn generation that
// fences it, the digest of its secret and the place its receipts reached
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
	// idx_worker_executions_session_status finds the executions for each session by status, so every session in a conversation is checked
	// for live executions in one look
	`CREATE INDEX IF NOT EXISTS idx_worker_executions_session_status ON worker_executions(session_id, status);
` +
	// idx_worker_executions_epoch finds the registered and running executions by the process epoch that owns them, so a takeover finds
	// them once the process has stopped
	`CREATE INDEX IF NOT EXISTS idx_worker_executions_epoch ON worker_executions(owner_epoch) WHERE status IN ('registered', 'running');
` +
	// worker_receipts keeps the answer to every write an execution made, by the write's place in the execution's stream, so the same write
	// sent again gets the same answer
	`
CREATE TABLE IF NOT EXISTS worker_receipts (
	execution_id TEXT NOT NULL REFERENCES worker_executions(execution_id) ON DELETE RESTRICT,
	sequence INTEGER NOT NULL CHECK (sequence > 0),
	payload_digest TEXT NOT NULL,
	result_json TEXT NOT NULL,
	PRIMARY KEY (execution_id, sequence)
);
`
