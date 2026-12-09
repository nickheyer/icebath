package sessions

// coordinationSchema makes the coordination tables with their indexes: compression locks, turn leases, background delegations and
// resumable subagents. compression_locks keeps who summarizes each session now, across processes, until the lock expires
const coordinationSchema = `
CREATE TABLE IF NOT EXISTS compression_locks (
	session_id TEXT PRIMARY KEY,
	holder TEXT NOT NULL,
	acquired_at REAL NOT NULL,
	expires_at REAL NOT NULL
);
` +
	// idx_compression_locks_expires orders the locks by expiry, so the expired locks are found without reading the rest
	`CREATE INDEX IF NOT EXISTS idx_compression_locks_expires ON compression_locks(expires_at);
` +
	// session_turn_leases keeps who runs the turn in each conversation now, across processes, until the lease expires
	`
CREATE TABLE IF NOT EXISTS session_turn_leases (
	conversation_id TEXT PRIMARY KEY,
	holder TEXT NOT NULL,
	acquired_at REAL NOT NULL,
	expires_at REAL NOT NULL
);
` +
	// idx_turn_leases_expires orders the leases by expiry, so the expired leases are found without reading the rest
	`CREATE INDEX IF NOT EXISTS idx_turn_leases_expires ON session_turn_leases(expires_at);
` +
	// async_delegations keeps each background delegation from its dispatch until its result is delivered, and every process that shares the
	// settings folder reads and claims these rows. Its record_json keeps the facts about a unit that icebath adds beyond the delivery
	// protocol: the title, message, transcripts, cost, charged, announced, explained, read and started_by fields, the subagent ids and the
	// conversation
	`
CREATE TABLE IF NOT EXISTS async_delegations (
	delegation_id TEXT PRIMARY KEY,
	profile TEXT NOT NULL,
	origin_session TEXT NOT NULL,
	origin_ui_session_id TEXT NOT NULL DEFAULT '',
	parent_session_id TEXT,
	origin_session_id TEXT NOT NULL DEFAULT '',
	state TEXT NOT NULL CHECK (state IN ('running', 'stalling', 'completed', 'error', 'failed', 'failure', 'timeout', 'interrupted', 'stalled', 'unknown')),
	dispatched_at REAL NOT NULL,
	completed_at REAL,
	updated_at REAL NOT NULL,
	event_json TEXT,
	result_json TEXT,
	task_json TEXT,
	record_json TEXT NOT NULL DEFAULT '{}',
	delivery_state TEXT NOT NULL DEFAULT 'pending' CHECK (delivery_state IN ('pending', 'delivered', 'dropped')),
	delivery_attempts INTEGER NOT NULL DEFAULT 0 CHECK (delivery_attempts >= 0),
	delivered_at REAL,
	owner TEXT,
	owner_execution_id TEXT,
	delivery_claim TEXT,
	delivery_claimed_at REAL
);
` +
	// idx_async_delegations_delivery orders the delegations by delivery state and completion time, so the next result to deliver is found
	// first
	`CREATE INDEX IF NOT EXISTS idx_async_delegations_delivery ON async_delegations(delivery_state, completed_at);
` +
	// idx_async_delegations_parent finds the delegations for each parent session in order of completion
	`CREATE INDEX IF NOT EXISTS idx_async_delegations_parent ON async_delegations(parent_session_id, completed_at);
` +
	// idx_async_delegations_running finds the delegations still running, so the sweep after a process stops reads only those
	`CREATE INDEX IF NOT EXISTS idx_async_delegations_running ON async_delegations(state) WHERE state = 'running';
` +
	// resumable_subagents keeps the subagents that can continue after their run ended or their process stopped
	`
CREATE TABLE IF NOT EXISTS resumable_subagents (
	subagent_id TEXT PRIMARY KEY,
	profile TEXT NOT NULL,
	state TEXT NOT NULL CHECK (state IN ('running', 'claimed', 'resumable', 'completed', 'stopped', 'superseded', 'expired')),
	pinned INTEGER NOT NULL DEFAULT 0,
	stop_cause TEXT,
	owner TEXT,
	record_json TEXT NOT NULL,
	created_at REAL NOT NULL,
	updated_at REAL NOT NULL,
	expires_at REAL
);
` +
	// idx_subagents_state orders the subagents in each state by when each was last updated
	`CREATE INDEX IF NOT EXISTS idx_subagents_state ON resumable_subagents(state, updated_at);
` +
	// idx_subagents_pinned finds the pinned subagents in order of their last update, so the startup sweep keeps their worktrees
	`CREATE INDEX IF NOT EXISTS idx_subagents_pinned ON resumable_subagents(pinned, updated_at) WHERE pinned = 1;
`
