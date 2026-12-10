package sessions

// coordinationSchema defines tables and indexes for compression locks, turn leases, async delegations, and resumable subagents.
// compression_locks records cross-process compression ownership until expiration.
const coordinationSchema = `
CREATE TABLE IF NOT EXISTS compression_locks (
	session_id TEXT PRIMARY KEY,
	holder TEXT NOT NULL,
	acquired_at REAL NOT NULL,
	expires_at REAL NOT NULL
);
` +
	// idx_compression_locks_expires indexes compression locks by expiration time.
	`CREATE INDEX IF NOT EXISTS idx_compression_locks_expires ON compression_locks(expires_at);
` +
	// session_turn_leases records cross-process turn ownership per conversation until expiration.
	`
CREATE TABLE IF NOT EXISTS session_turn_leases (
	conversation_id TEXT PRIMARY KEY,
	holder TEXT NOT NULL,
	acquired_at REAL NOT NULL,
	expires_at REAL NOT NULL
);
` +
	// idx_turn_leases_expires indexes turn leases by expiration time.
	`CREATE INDEX IF NOT EXISTS idx_turn_leases_expires ON session_turn_leases(expires_at);
` +
	// async_delegations tracks background delegations from dispatch until delivery across shared processes.
	// record_json stores presentation and tracking metadata (title, message, transcripts, cost, delivery flags, subagent IDs).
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
	// idx_async_delegations_delivery orders pending delegations by completion time.
	`CREATE INDEX IF NOT EXISTS idx_async_delegations_delivery ON async_delegations(delivery_state, completed_at);
` +
	// idx_async_delegations_parent orders delegations per parent session by completion time.
	`CREATE INDEX IF NOT EXISTS idx_async_delegations_parent ON async_delegations(parent_session_id, completed_at);
` +
	// idx_async_delegations_running indexes active running delegations for crash recovery sweeps.
	`CREATE INDEX IF NOT EXISTS idx_async_delegations_running ON async_delegations(state) WHERE state = 'running';
` +
	// resumable_subagents tracks subagent sessions eligible to resume after stopping or server restart.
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
	// idx_subagents_state orders subagents per state by last update time.
	`CREATE INDEX IF NOT EXISTS idx_subagents_state ON resumable_subagents(state, updated_at);
` +
	// idx_subagents_pinned indexes pinned subagents so startup sweeps preserve their worktrees.
	`CREATE INDEX IF NOT EXISTS idx_subagents_pinned ON resumable_subagents(pinned, updated_at) WHERE pinned = 1;
`
