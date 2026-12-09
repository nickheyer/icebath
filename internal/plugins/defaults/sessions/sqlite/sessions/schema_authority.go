package sessions

// authoritySchema makes the runtime authority tables with their indexes: process epochs, the admission ledger, the records that a delete
// retires, the receipts of local conversations, history controls, API bindings and mutation receipts. runtime_epochs numbers every start
// that a session process makes on the file, with one live row per process. A write carries the epoch its process began, and the store
// refuses the write as stale once that row is retired or belongs to another process
const authoritySchema = `
CREATE TABLE IF NOT EXISTS runtime_epochs (
	epoch INTEGER PRIMARY KEY AUTOINCREMENT,
	holder TEXT NOT NULL,
	instance TEXT NOT NULL,
	began_at REAL NOT NULL,
	retired_at REAL
);
` +
	// idx_runtime_epochs_live keeps one live row for each process
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_runtime_epochs_live ON runtime_epochs(holder) WHERE retired_at IS NULL;
` +
	// admissions keeps the inputs sent to sessions from their acceptance until past the end of their turn, so the same input sent again
	// gets the same answer, and a turn that was cut short is found by the process that takes its session up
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
	// idx_ledger_pending orders the inputs for each session by status and arrival, so the next queued input is found in one look
	`CREATE INDEX IF NOT EXISTS idx_ledger_pending ON admissions(session_id, status, seq);
` +
	// idx_ledger_request finds the inputs by sender and request id in any session: a schedule finds its runs by its own request ids, and an
	// API client's request id is checked to point at one session only
	`CREATE INDEX IF NOT EXISTS idx_ledger_request ON admissions(principal_id, request_id, session_id);
` +
	// idx_ledger_settled orders the settled results that compaction has not reached, oldest first, so the compaction reads them in order
	// and stops early
	`CREATE INDEX IF NOT EXISTS idx_ledger_settled ON admissions(settled_at) WHERE status = 'terminal' AND compacted = 0;
` +
	// idx_ledger_epoch finds the started inputs by the process epoch that started them, so a takeover finds them once the process has
	// stopped
	`CREATE INDEX IF NOT EXISTS idx_ledger_epoch ON admissions(owner_epoch) WHERE status = 'started';
` +
	// retired_sessions keeps the ids taken out of the store, which no create, admission or route may use again. The id a user deleted stays
	// retired for good, and the id a sweep removed expires once it is a week old
	`
CREATE TABLE IF NOT EXISTS retired_sessions (
	session_id TEXT PRIMARY KEY,
	retired_at REAL NOT NULL,
	expires INTEGER NOT NULL DEFAULT 0 CHECK (expires IN (0, 1))
);
` +
	// idx_retired_sessions_expiring orders the ids that a sweep retired by age, so the reaper finds every id past the horizon
	`CREATE INDEX IF NOT EXISTS idx_retired_sessions_expiring ON retired_sessions(retired_at) WHERE expires = 1;
` +
	// retired_admissions keeps for a week the settled inputs of deleted sessions, so the same input sent again still gets the same answer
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
	// idx_retired_admissions_at orders the retired inputs by age, so the reaper finds every input older than the horizon
	`CREATE INDEX IF NOT EXISTS idx_retired_admissions_at ON retired_admissions(retired_at);
` +
	// idx_retired_admissions_request finds the retired inputs by sender and request id, so a request id that an API client spent on a
	// deleted session is refused for any other session
	`CREATE INDEX IF NOT EXISTS idx_retired_admissions_request ON retired_admissions(principal_id, request_id, session_id);
` +
	// retired_workers keeps the ended executions of deleted sessions with the digest for every write they made, and the result only for the
	// write that finished each execution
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
	// idx_retired_workers_at orders the retired executions by age, so the reaper finds every execution older than the horizon
	`CREATE INDEX IF NOT EXISTS idx_retired_workers_at ON retired_workers(retired_at);
` +
	// session_receipts keeps a receipt for each local conversation: who reserved it, on which route, the session that the conversation
	// routes to now, the settings frozen with it, and in picks_json the policy operations that a branch copied with the settings of its
	// parent as picks of the user, NULL for a receipt that copied none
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
	// idx_receipts_target finds the receipts by the session each routes to now and holds the creation id of each, so a lookup by target
	// and the boot scan of every receipt never read the settings frozen in a receipt
	`CREATE INDEX IF NOT EXISTS idx_receipts_target ON session_receipts(target_id, session_id);
` +
	// session_receipt_segments lists in order the sessions that each local conversation ran through, so the receipt that owns a session is
	// found from the session
	`
CREATE TABLE IF NOT EXISTS session_receipt_segments (
	segment_id TEXT PRIMARY KEY,
	owner_id TEXT NOT NULL REFERENCES session_receipts(session_id) ON DELETE CASCADE,
	position INTEGER NOT NULL
);
` +
	// idx_receipt_segments_owner lists the sessions for each receipt in order
	`CREATE INDEX IF NOT EXISTS idx_receipt_segments_owner ON session_receipt_segments(owner_id, position);
` +
	// history_controls keeps who may read the history of a session without a receipt, which is a session that was imported or restored
	`
CREATE TABLE IF NOT EXISTS history_controls (
	session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
	binding TEXT NOT NULL
);
` +
	// api_bindings keeps the receipt for each session that the API server bound
	`
CREATE TABLE IF NOT EXISTS api_bindings (
	session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
	receipt_json TEXT NOT NULL
);
` +
	// api_conversations maps the keys that API clients declared for their conversations to the sessions they name
	`
CREATE TABLE IF NOT EXISTS api_conversations (
	declared_key TEXT PRIMARY KEY,
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE
);
` +
	// idx_api_conversations_session finds the declared keys for each session, so the cascade from a deleted session reads only its own keys
	`CREATE INDEX IF NOT EXISTS idx_api_conversations_session ON api_conversations(session_id);
` +
	// mutation_receipts keeps what each receipted session change answered, by the fingerprint of the change, so the same change sent again
	// gets the same answer. A row has no link to its session, because it outlives the session until the reaper removes it with the
	// tombstones
	`
CREATE TABLE IF NOT EXISTS mutation_receipts (
	fingerprint TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	receipt_json TEXT NOT NULL,
	created_at REAL NOT NULL
);
` +
	// idx_mutation_receipts_session finds the receipts for each session
	`CREATE INDEX IF NOT EXISTS idx_mutation_receipts_session ON mutation_receipts(session_id);
` +
	// retired_media keeps the files that a deleted session or a settled input may have been the last to use, so the collector removes each
	// file once nothing else points at it
	`
CREATE TABLE IF NOT EXISTS retired_media (
	key TEXT PRIMARY KEY,
	kind TEXT NOT NULL CHECK (kind IN ('media', 'spillover')),
	value_json TEXT NOT NULL
);
` +
	// idx_retired_media_kind reads the candidates of one kind in key order, so the collector's read of a kind with no candidate is one probe
	`CREATE INDEX IF NOT EXISTS idx_retired_media_kind ON retired_media(kind, key);
`
