package sessions

import (
	"context"
	"database/sql"
	"slices"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// schema defines the core session database tables, indexes, and triggers.
const schema = `
CREATE TABLE IF NOT EXISTS state_meta (
	key TEXT PRIMARY KEY,
	value TEXT
);

CREATE TABLE IF NOT EXISTS system_prompts (
	hash TEXT PRIMARY KEY,
	prompt TEXT NOT NULL
);
` +
	// runtime_revision tracks committed session-record updates for optimistic concurrency.
	// runtime_generation tracks started turns so stale turn writes are rejected.
	// fork_after_row_id marks the highest source message ID copied into a branch (0 if none).
	// handoff_claimer identifies the process claiming a chat handoff; tools_hash references system_prompts.
	// abandoned_by keeps the key of an owner process that stopped while it held the open session, without releasing it (a crash or a
	// kill), from the moment another process clears that owner until the session ends; Abandoned lists such sessions.
	`
CREATE TABLE IF NOT EXISTS sessions (
	id TEXT PRIMARY KEY,
	profile TEXT NOT NULL,
	source TEXT NOT NULL,
	surface TEXT NOT NULL DEFAULT '',
	owner TEXT NOT NULL DEFAULT '',
	owner_since REAL,
	abandoned_by TEXT NOT NULL DEFAULT '',
	runtime_revision INTEGER NOT NULL DEFAULT 0,
	runtime_generation INTEGER NOT NULL DEFAULT 0,
	created_by TEXT NOT NULL DEFAULT '',
	relation TEXT NOT NULL DEFAULT '',
	conversation_id TEXT NOT NULL DEFAULT '',
	subagent_id TEXT,
	transcript_path TEXT,
	account TEXT NOT NULL DEFAULT '',
	effort TEXT NOT NULL DEFAULT '',
	speed TEXT NOT NULL DEFAULT '',
	route_from TEXT NOT NULL DEFAULT '',
	user_id TEXT,
	session_key TEXT,
	chat_id TEXT,
	chat_type TEXT,
	thread_id TEXT,
	display_name TEXT,
	origin_json TEXT,
	transport_profile TEXT,
	model TEXT,
	model_config TEXT,
	system_prompt_hash TEXT REFERENCES system_prompts(hash),
	tool_names TEXT,
	tools_hash TEXT REFERENCES system_prompts(hash),
	prompt_cache_clock TEXT,
	parent_session_id TEXT REFERENCES sessions(id),
	fork_after_row_id INTEGER NOT NULL DEFAULT 0,
	project_id TEXT,
	started_at REAL NOT NULL,
	ended_at REAL,
	end_reason TEXT,
	expiry_finalized INTEGER NOT NULL DEFAULT 0,
	message_count INTEGER NOT NULL DEFAULT 0,
	tool_call_count INTEGER NOT NULL DEFAULT 0,
	api_call_count INTEGER NOT NULL DEFAULT 0,
	input_tokens INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	cache_read_tokens INTEGER NOT NULL DEFAULT 0,
	cache_write_tokens INTEGER NOT NULL DEFAULT 0,
	reasoning_tokens INTEGER NOT NULL DEFAULT 0,
	cwd TEXT,
	git_branch TEXT,
	git_repo_root TEXT,
	git_metadata_generation INTEGER NOT NULL DEFAULT 0,
	billing_provider TEXT,
	billing_base_url TEXT,
	billing_mode TEXT,
	estimated_cost_usd REAL,
	actual_cost_usd REAL,
	cost_status TEXT,
	cost_source TEXT,
	pricing_version TEXT,
	title TEXT,
	title_source TEXT,
	last_activity_at REAL,
	last_activity_description TEXT,
	last_activity_provenance TEXT,
	handoff_state TEXT,
	handoff_platform TEXT,
	handoff_error TEXT,
	handoff_claimer TEXT,
	compression_failure_cooldown_until REAL,
	compression_failure_error TEXT,
	compression_fallback_streak INTEGER NOT NULL DEFAULT 0,
	compression_ineffective_count INTEGER NOT NULL DEFAULT 0,
	compression_recovery_deadline REAL,
	compression_overload_streak INTEGER NOT NULL DEFAULT 0,
	compressions INTEGER NOT NULL DEFAULT 0,
	rewind_count INTEGER NOT NULL DEFAULT 0,
	archived INTEGER NOT NULL DEFAULT 0,
	auto_archived INTEGER NOT NULL DEFAULT 0,
	pinned INTEGER NOT NULL DEFAULT 0,
	hidden INTEGER NOT NULL DEFAULT 0,
	approval_mode TEXT NOT NULL DEFAULT '',
	last_read_at REAL,
	transcript_revision INTEGER NOT NULL DEFAULT 0,
	stored_messages INTEGER NOT NULL DEFAULT 0
);
` +
	// display_slot records the first row ID stored for a message_uid in a session (NULL on the original row) so copies align in display order.
	// display_metadata stores JSON UI hints ($.content_refused.notice, $.error_surface); admission records the turn input ID.
	// once_key deduplicates one-time conversation entries (delegation:<id>:<notice> or completion:<admission_id>).
	`
CREATE TABLE IF NOT EXISTS messages (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id TEXT NOT NULL REFERENCES sessions(id),
	role TEXT NOT NULL,
	content TEXT,
	tool_calls TEXT,
	tool_call_id TEXT,
	tool_name TEXT,
	effect_disposition TEXT,
	timestamp REAL NOT NULL,
	token_count INTEGER,
	finish_reason TEXT,
	reasoning TEXT,
	failed INTEGER NOT NULL DEFAULT 0,
	payload BLOB,
	active INTEGER NOT NULL DEFAULT 1,
	compacted INTEGER NOT NULL DEFAULT 0,
	summary INTEGER NOT NULL DEFAULT 0,
	api_content TEXT,
	display_kind TEXT,
	display_slot INTEGER,
	display_metadata TEXT,
	model_only INTEGER NOT NULL DEFAULT 0,
	message_uid TEXT NOT NULL,
	absorbed_message_uids TEXT,
	tool_call_uids TEXT,
	tool_call_uid TEXT,
	platform_message_id TEXT,
	observed INTEGER NOT NULL DEFAULT 0,
	admission TEXT,
	once_key TEXT
);
` +
	// unpriced_calls counts calls with unknown cost omitted from estimated_cost_usd; included_calls counts subscription-covered calls.
	// billing_mode separates calls on the same route across billing modes; cost_status and cost_source store the latest report values.
	`
CREATE TABLE IF NOT EXISTS session_model_usage (
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	model TEXT NOT NULL,
	billing_provider TEXT NOT NULL DEFAULT '',
	billing_base_url TEXT NOT NULL DEFAULT '',
	billing_mode TEXT NOT NULL DEFAULT '',
	task TEXT NOT NULL DEFAULT '',
	api_call_count INTEGER NOT NULL DEFAULT 0,
	input_tokens INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	cache_read_tokens INTEGER NOT NULL DEFAULT 0,
	cache_write_tokens INTEGER NOT NULL DEFAULT 0,
	reasoning_tokens INTEGER NOT NULL DEFAULT 0,
	estimated_cost_usd REAL NOT NULL DEFAULT 0,
	actual_cost_usd REAL NOT NULL DEFAULT 0,
	cost_status TEXT,
	cost_source TEXT,
	unpriced_calls INTEGER NOT NULL DEFAULT 0,
	included_calls INTEGER NOT NULL DEFAULT 0,
	first_seen REAL,
	last_seen REAL,
	PRIMARY KEY (session_id, model, billing_provider, billing_base_url, billing_mode, task)
);

CREATE TABLE IF NOT EXISTS session_delegations (
	delegation_id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	started_by TEXT NOT NULL DEFAULT '',
	completed_at REAL NOT NULL,
	failed INTEGER NOT NULL DEFAULT 0,
	record_json TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS session_notes (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	after_id INTEGER NOT NULL DEFAULT 0,
	text TEXT NOT NULL,
	created_at REAL NOT NULL
);
` +
	// changes logs each modified session and writing process so other processes' watchers are notified.
	`
CREATE TABLE IF NOT EXISTS changes (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	writer TEXT NOT NULL,
	session_id TEXT NOT NULL,
	at REAL NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_sessions_source ON sessions(source);
CREATE INDEX IF NOT EXISTS idx_sessions_profile ON sessions(profile);
CREATE INDEX IF NOT EXISTS idx_sessions_parent ON sessions(parent_session_id);
CREATE INDEX IF NOT EXISTS idx_sessions_started ON sessions(started_at DESC);
CREATE INDEX IF NOT EXISTS idx_sessions_activity ON sessions(COALESCE(last_activity_at, started_at) DESC, started_at DESC);
` +
	// idx_sessions_profile_activity and idx_sessions_profile_started cover paginated session listings in both sort orders.
	`CREATE INDEX IF NOT EXISTS idx_sessions_profile_activity ON sessions(profile, COALESCE(last_activity_at, started_at) DESC, started_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_sessions_profile_started ON sessions(profile, started_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_sessions_session_key ON sessions(session_key, started_at DESC);
CREATE INDEX IF NOT EXISTS idx_sessions_peer ON sessions(source, user_id, chat_id, chat_type, thread_id, started_at DESC);
CREATE INDEX IF NOT EXISTS idx_sessions_handoff ON sessions(handoff_state, started_at);
CREATE INDEX IF NOT EXISTS idx_sessions_prompt ON sessions(system_prompt_hash);
CREATE UNIQUE INDEX IF NOT EXISTS idx_sessions_title_unique ON sessions(profile, title) WHERE title IS NOT NULL;
` +
	// idx_sessions_project_id indexes project sessions; idx_sessions_tool_names indexes tool-set signatures.
	`CREATE INDEX IF NOT EXISTS idx_sessions_project_id ON sessions(project_id) WHERE project_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_sessions_tool_names ON sessions(tool_names);
` +
	// idx_sessions_relation indexes child sessions by parent ID and relation.
	`CREATE INDEX IF NOT EXISTS ` + relationIndex + ` ON sessions(parent_session_id, relation);
` +
	// idx_sessions_conversation orders sessions within a compression conversation.
	`CREATE INDEX IF NOT EXISTS idx_sessions_conversation ON sessions(conversation_id, started_at);
` +
	// idx_sessions_owner indexes active process ownership.
	`CREATE INDEX IF NOT EXISTS idx_sessions_owner ON sessions(owner) WHERE owner <> '';
` +
	// idx_sessions_abandoned indexes the open sessions an owner that stopped without releasing them left.
	`CREATE INDEX IF NOT EXISTS idx_sessions_abandoned ON sessions(abandoned_by) WHERE abandoned_by <> '';
` +
	`CREATE INDEX IF NOT EXISTS idx_messages_session ON messages(session_id, id);
CREATE INDEX IF NOT EXISTS idx_messages_session_active ON messages(session_id, active, id);
CREATE INDEX IF NOT EXISTS idx_messages_session_uid ON messages(session_id, message_uid);
` +
	// idx_messages_session_shown covers visible message counts in display order without reading message rows.
	`CREATE INDEX IF NOT EXISTS idx_messages_session_shown ON messages(session_id, COALESCE(display_slot, id), id, model_only, active, compacted);
` +
	// idx_messages_time orders messages chronologically for bounded time-ordered search scans.
	`CREATE INDEX IF NOT EXISTS ` + timeIndex + ` ON messages(timestamp, id);
` +
	// idx_messages_session_time and idx_messages_session_state_time index per-session message timestamps.
	`CREATE INDEX IF NOT EXISTS idx_messages_session_time ON messages(session_id, timestamp);
CREATE INDEX IF NOT EXISTS idx_messages_session_state_time ON messages(session_id, active, timestamp);
` +
	// Partial and sparse message indexes for once keys, tool calls, compacted rows, and platform message IDs.
	`CREATE INDEX IF NOT EXISTS idx_messages_once ON messages(once_key) WHERE once_key IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_messages_session_call_uid ON messages(session_id, tool_call_uid) WHERE tool_call_uid IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_messages_session_archived ON messages(session_id) WHERE active = 0 AND compacted = 1;
CREATE INDEX IF NOT EXISTS idx_messages_assistant_calls_by_session ON messages(session_id) WHERE role = 'assistant' AND tool_calls IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_messages_platform_msg_id ON messages(session_id, platform_message_id) WHERE platform_message_id IS NOT NULL;
` +
	// idx_session_model_usage_session and idx_session_model_usage_model index usage rows by session and model.
	`CREATE INDEX IF NOT EXISTS idx_session_model_usage_session ON session_model_usage(session_id);
CREATE INDEX IF NOT EXISTS idx_session_model_usage_model ON session_model_usage(model);
CREATE INDEX IF NOT EXISTS idx_notes_session ON session_notes(session_id, seq);
CREATE INDEX IF NOT EXISTS idx_delegations_session ON session_delegations(session_id, completed_at);
CREATE INDEX IF NOT EXISTS idx_changes_at ON changes(at);
` +
	// Change-feed triggers notify other processes when sessions or session_notes are modified.
	`
CREATE TRIGGER IF NOT EXISTS sessions_changed_insert AFTER INSERT ON sessions
BEGIN
	INSERT INTO changes (writer, session_id, at) VALUES (` + writerFunction + `(), new.id, (julianday('now') - 2440587.5) * 86400.0);
END;

CREATE TRIGGER IF NOT EXISTS sessions_changed_update AFTER UPDATE ON sessions
BEGIN
	INSERT INTO changes (writer, session_id, at) VALUES (` + writerFunction + `(), new.id, (julianday('now') - 2440587.5) * 86400.0);
END;

CREATE TRIGGER IF NOT EXISTS sessions_changed_delete AFTER DELETE ON sessions
BEGIN
	INSERT INTO changes (writer, session_id, at) VALUES (` + writerFunction + `(), old.id, (julianday('now') - 2440587.5) * 86400.0);
END;

CREATE TRIGGER IF NOT EXISTS session_notes_changed AFTER INSERT ON session_notes
BEGIN
	INSERT INTO changes (writer, session_id, at) VALUES (` + writerFunction + `(), new.session_id, (julianday('now') - 2440587.5) * 86400.0);
END;
` +
	// messages_revision increments transcript_revision on in-place message updates that leave message counts and max IDs unchanged.
	`
CREATE TRIGGER IF NOT EXISTS messages_revision AFTER UPDATE ON messages
BEGIN
	UPDATE sessions SET transcript_revision = transcript_revision + 1 WHERE id IN (old.session_id, new.session_id);
END;
` +
	// Triggers maintaining stored_messages (all messages including rewound and compacted rows) for each session.
	`
CREATE TRIGGER IF NOT EXISTS ` + storedInsert + ` AFTER INSERT ON messages
BEGIN
	UPDATE sessions SET stored_messages = stored_messages + 1 WHERE id = new.session_id;
END;

CREATE TRIGGER IF NOT EXISTS ` + storedDelete + ` AFTER DELETE ON messages
BEGIN
	UPDATE sessions SET stored_messages = stored_messages - 1 WHERE id = old.session_id;
END;

CREATE TRIGGER IF NOT EXISTS ` + storedMove + ` AFTER UPDATE OF session_id ON messages WHEN old.session_id IS NOT new.session_id
BEGIN
	UPDATE sessions SET stored_messages = stored_messages - 1 WHERE id = old.session_id;
	UPDATE sessions SET stored_messages = stored_messages + 1 WHERE id = new.session_id;
END;
`

// goalKey is the model_config key for a session's goal, indexed first by keyIndexes and propagated on continuation.
const goalKey = "_goal"

// relationIndex is the parent-session relation index name.
const relationIndex = "idx_sessions_relation"

// timeIndex is the message timestamp index name.
const timeIndex = "idx_messages_time"

// Triggers maintaining stored_messages counts per session; missing triggers trigger a recount after recreation.
const (
	storedInsert = "messages_stored_insert"
	storedDelete = "messages_stored_delete"
	storedMove   = "messages_stored_move"
)

// recountStored recomputes stored_messages for every session.
const recountStored = `UPDATE sessions SET stored_messages = (SELECT COUNT(*) FROM messages m WHERE m.session_id = sessions.id)`

// tableFragments returns the schema DDL fragments for tables, indexes, and triggers in creation order.
var tableFragments = sync.OnceValue(func() []string {
	return []string{schema, authoritySchema, coordinationSchema, workersSchema, gatewaySchema, displaySchema, housekeepingSchema()}
})

// searchFragments returns the schema DDL fragments for the FTS5 word, trigram, and bigram indexes.
var searchFragments = sync.OnceValue(func() []string { return []string{ftsSchema(), trigramSchema(), bigramSchema()} })

// declare parses the full database schema including keyIndexes and searchFragments after registering custom SQL functions.
func declare(ctx context.Context, keys ...string) (*sqlitex.Schema, error) {
	if err := registerFunctions(); err != nil {
		return nil, err
	}
	return sqlitex.Declare(ctx, slices.Concat(tableFragments(), keyIndexes(keys...), searchFragments())...)
}

// laySchema creates every table, key index and search index of the declared schema in the new database db in one transaction, so the
// file takes a single commit instead of one per statement and nobody sees it half made.
func laySchema(ctx context.Context, db *sql.DB, keys ...string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, ddl := range slices.Concat(tableFragments(), keyIndexes(keys...), searchFragments()) {
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// shadowSuffixes lists FTS5 shadow table suffixes.
var shadowSuffixes = []string{"content", "data", "docsize", "idx", "config"}

// dropOrphanShadows removes leftover FTS5 shadow tables when their virtual table
// is missing (for example after sqlite3 .recover), returning the repaired index names.
func dropOrphanShadows(ctx context.Context, q querier, families ...string) ([]string, error) {
	var repaired []string
	for _, family := range families {
		var live int
		if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ? AND sql LIKE 'CREATE VIRTUAL TABLE%'`,
			family).Scan(&live); err != nil {
			return repaired, err
		}
		if live > 0 {
			continue
		}
		names := make([]any, len(shadowSuffixes))
		for i, suffix := range shadowSuffixes {
			names[i] = family + "_" + suffix
		}
		rows, err := q.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name IN (`+marks(len(names))+`) ORDER BY name`, names...)
		if err != nil {
			return repaired, err
		}
		orphans, err := collect(rows)
		if err != nil {
			return repaired, err
		}
		if len(orphans) == 0 {
			continue
		}
		for _, name := range orphans {
			if _, err := q.ExecContext(ctx, "DROP TABLE "+sqlitex.Quote(name)); err != nil {
				return repaired, err
			}
		}
		log.Warn().Str("index", family).Strs("tables", orphans).
			Msg("Dropped orphaned search index shadow tables; rebuilding index from stored messages")
		repaired = append(repaired, family)
	}
	return repaired, nil
}
