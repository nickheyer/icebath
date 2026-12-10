package sessions

// authoritySchema defines the runtime authority tables and indexes for epochs,
// admissions, retirement tombstones, receipts, bindings, and media candidates.
// runtime_epochs enforces at most one unretired epoch per holder; stale-epoch writes are rejected.
const authoritySchema = `
CREATE TABLE IF NOT EXISTS runtime_epochs (
	epoch INTEGER PRIMARY KEY AUTOINCREMENT,
	holder TEXT NOT NULL,
	instance TEXT NOT NULL,
	began_at REAL NOT NULL,
	retired_at REAL
);
` +
	// idx_runtime_epochs_live enforces one active epoch per holder.
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_runtime_epochs_live ON runtime_epochs(holder) WHERE retired_at IS NULL;
` +
	// admissions tracks inputs from admission through settlement for idempotent retry and crash recovery.
	`
CREATE TABLE IF NOT EXISTS admissions (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	admission_id TEXT NOT NULL UNIQUE,
	request_id TEXT NOT NULL,
	principal_id TEXT NOT NULL,
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE RESTRICT,
	lineage_json TEXT NOT NULL,
	payload_json TEXT NOT NULL,
	payload_digest TEXT NOT NULL,
	intent TEXT NOT NULL CHECK (intent IN ('queue', 'steer', 'redirect')),
	status TEXT NOT NULL CHECK (status IN ('queued', 'started', 'unknown', 'terminal')),
	outcome TEXT,
	owner_epoch INTEGER,
	generation INTEGER,
	created_at REAL NOT NULL,
	started_at REAL,
	attempts INTEGER NOT NULL DEFAULT 0,
	result_json TEXT,
	settled_at REAL,
	compacted INTEGER NOT NULL DEFAULT 0,
	UNIQUE (principal_id, session_id, request_id),
	CHECK (status <> 'started' OR (owner_epoch IS NOT NULL AND generation IS NOT NULL))
);
` +
	// idx_ledger_pending orders pending admissions per session by status and arrival sequence.
	`CREATE INDEX IF NOT EXISTS idx_ledger_pending ON admissions(session_id, status, seq);
` +
	// idx_ledger_request looks up admissions by (principal_id, request_id) across sessions.
	`CREATE INDEX IF NOT EXISTS idx_ledger_request ON admissions(principal_id, request_id, session_id);
` +
	// idx_ledger_settled orders uncompacted terminal admissions by settlement time.
	`CREATE INDEX IF NOT EXISTS idx_ledger_settled ON admissions(settled_at) WHERE status = 'terminal' AND compacted = 0;
` +
	// idx_ledger_epoch indexes started admissions by owner_epoch for takeover recovery.
	`CREATE INDEX IF NOT EXISTS idx_ledger_epoch ON admissions(owner_epoch) WHERE status = 'started';
` +
	// retired_sessions fences deleted or swept session IDs against reuse; user deletes are permanent and sweep markers expire after 7 days.
	`
CREATE TABLE IF NOT EXISTS retired_sessions (
	session_id TEXT PRIMARY KEY,
	retired_at REAL NOT NULL,
	expires INTEGER NOT NULL DEFAULT 0 CHECK (expires IN (0, 1))
);
` +
	// idx_retired_sessions_expiring indexes expiring sweep markers by retired_at.
	`CREATE INDEX IF NOT EXISTS idx_retired_sessions_expiring ON retired_sessions(retired_at) WHERE expires = 1;
` +
	// retired_admissions preserves settled admission metadata for deleted sessions during the 7-day retry window.
	`
CREATE TABLE IF NOT EXISTS retired_admissions (
	admission_id TEXT PRIMARY KEY,
	seq INTEGER NOT NULL,
	request_id TEXT NOT NULL,
	principal_id TEXT NOT NULL,
	session_id TEXT NOT NULL,
	payload_digest TEXT NOT NULL,
	intent TEXT NOT NULL,
	outcome TEXT,
	owner_epoch INTEGER,
	generation INTEGER,
	result_json TEXT,
	retired_at REAL NOT NULL,
	UNIQUE (principal_id, session_id, request_id)
);
` +
	// idx_retired_admissions_at orders retired admissions by retirement time for pruning.
	`CREATE INDEX IF NOT EXISTS idx_retired_admissions_at ON retired_admissions(retired_at);
` +
	// idx_retired_admissions_request indexes retired admissions by (principal_id, request_id) to block cross-session reuse.
	`CREATE INDEX IF NOT EXISTS idx_retired_admissions_request ON retired_admissions(principal_id, request_id, session_id);
` +
	// retired_workers stores ended worker executions for deleted sessions with receipt digests and finish-only results.
	`
CREATE TABLE IF NOT EXISTS retired_workers (
	execution_id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	kind TEXT NOT NULL,
	owner_epoch INTEGER NOT NULL,
	generation INTEGER NOT NULL,
	last_sequence INTEGER NOT NULL,
	receipts_json TEXT NOT NULL,
	retired_at REAL NOT NULL
);
` +
	// idx_retired_workers_at orders retired worker executions by retirement time for pruning.
	`CREATE INDEX IF NOT EXISTS idx_retired_workers_at ON retired_workers(retired_at);
` +
	// session_receipts records local conversation reservations, current target session, frozen policy, and copied branch policy picks.
	`
CREATE TABLE IF NOT EXISTS session_receipts (
	session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE RESTRICT,
	profile TEXT NOT NULL,
	principal_id TEXT NOT NULL,
	request_id TEXT NOT NULL,
	route TEXT NOT NULL,
	target_id TEXT NOT NULL,
	entry_json TEXT NOT NULL,
	policy_json TEXT NOT NULL,
	lineage_json TEXT,
	created_at REAL NOT NULL,
	picks_json TEXT
);
` +
	// idx_receipts_target indexes receipts by target_id and session_id without scanning frozen policy JSON.
	`CREATE INDEX IF NOT EXISTS idx_receipts_target ON session_receipts(target_id, session_id);
` +
	// session_receipt_segments maps each session segment to its owning local conversation receipt in order.
	`
CREATE TABLE IF NOT EXISTS session_receipt_segments (
	segment_id TEXT PRIMARY KEY,
	owner_id TEXT NOT NULL REFERENCES session_receipts(session_id) ON DELETE CASCADE,
	position INTEGER NOT NULL
);
` +
	// idx_receipt_segments_owner orders segments per receipt by position.
	`CREATE INDEX IF NOT EXISTS idx_receipt_segments_owner ON session_receipt_segments(owner_id, position);
` +
	// history_controls stores access bindings for imported or restored sessions without a local receipt.
	`
CREATE TABLE IF NOT EXISTS history_controls (
	session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
	binding TEXT NOT NULL
);
` +
	// api_bindings stores binding receipts for API-created sessions.
	`
CREATE TABLE IF NOT EXISTS api_bindings (
	session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
	receipt_json TEXT NOT NULL
);
` +
	// api_conversations maps API-declared conversation keys to sessions.
	`
CREATE TABLE IF NOT EXISTS api_conversations (
	declared_key TEXT PRIMARY KEY,
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE
);
` +
	// idx_api_conversations_session indexes declared keys by session_id for cascading deletes.
	`CREATE INDEX IF NOT EXISTS idx_api_conversations_session ON api_conversations(session_id);
` +
	// mutation_receipts stores idempotent mutation responses by fingerprint and outlives deleted sessions until reaped.
	`
CREATE TABLE IF NOT EXISTS mutation_receipts (
	fingerprint TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	receipt_json TEXT NOT NULL,
	created_at REAL NOT NULL
);
` +
	// idx_mutation_receipts_session indexes mutation receipts by session_id.
	`CREATE INDEX IF NOT EXISTS idx_mutation_receipts_session ON mutation_receipts(session_id);
` +
	// retired_media records media and spillover file candidates awaiting garbage collection.
	`
CREATE TABLE IF NOT EXISTS retired_media (
	key TEXT PRIMARY KEY,
	kind TEXT NOT NULL CHECK (kind IN ('media', 'spillover')),
	value_json TEXT NOT NULL
);
` +
	// idx_retired_media_kind indexes retired_media by kind and key for ordered collection scans.
	`CREATE INDEX IF NOT EXISTS idx_retired_media_kind ON retired_media(kind, key);
`
