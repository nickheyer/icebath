package sessions

import (
	"context"
	"slices"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// schema makes the core session database tables with their indexes and triggers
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
	// In sessions, runtime_revision counts the committed changes to the session runtime record, and the store refuses a change that
	// carries an older revision, because another change came first. runtime_generation counts the turns the session started, and the
	// store refuses a write from an earlier turn, which carries an older generation. fork_after_row_id is the highest message id that a
	// branch copied from its source session, or 0 when the branch copied nothing, so the store finds the first message the branch wrote.
	// handoff_claimer is the process key for the icebath that claimed the session's move to a chat app, so the store recognizes a claim
	// from a process that stopped. tools_hash keys the system_prompts row with the JSON tool list that the session prompt used
	`
CREATE TABLE IF NOT EXISTS sessions (
	id TEXT PRIMARY KEY,
	profile TEXT NOT NULL,
	source TEXT NOT NULL,
	surface TEXT NOT NULL DEFAULT '',
	owner TEXT NOT NULL DEFAULT '',
	owner_since REAL,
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
	yolo INTEGER NOT NULL DEFAULT 0,
	last_read_at REAL,
	transcript_revision INTEGER NOT NULL DEFAULT 0,
	stored_messages INTEGER NOT NULL DEFAULT 0
);
` +
	// In messages, display_slot is the row id where the session first stored a message with the same message_uid, and NULL on that first
	// row. The statement that inserts a row sets the slot, and no later write changes it, so every copy of a message shows at the place
	// where the session first stored the message. display_metadata is a JSON object for the client to draw beside the text:
	// $.content_refused.notice and $.error_surface. admission is the input id for the turn that appended a user row, so the gateway can
	// ask whether the store accepted an input. once_key keys a result that lands once in a conversation: delegation:<id>:<notice> or
	// completion:<admission id>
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
	// In session_model_usage, unpriced_calls counts the calls with an unknown cost, which estimated_cost_usd leaves out, and included_calls
	// counts the calls that a subscription covers. billing_mode is part of the key, so the calls for one route under two billing modes stay
	// apart. cost_status and cost_source keep the latest status and source that a usage report gave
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
	// The changes table records the session that each write changed and the process that made the write. Watchers in other processes read
	// these rows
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
	// idx_sessions_profile_activity and idx_sessions_profile_started keep the sessions for each profile in both list orders, so a listing
	// page reads the sessions in order and stops once the page is full
	`CREATE INDEX IF NOT EXISTS idx_sessions_profile_activity ON sessions(profile, COALESCE(last_activity_at, started_at) DESC, started_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_sessions_profile_started ON sessions(profile, started_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_sessions_session_key ON sessions(session_key, started_at DESC);
CREATE INDEX IF NOT EXISTS idx_sessions_peer ON sessions(source, user_id, chat_id, chat_type, thread_id, started_at DESC);
CREATE INDEX IF NOT EXISTS idx_sessions_handoff ON sessions(handoff_state, started_at);
CREATE INDEX IF NOT EXISTS idx_sessions_prompt ON sessions(system_prompt_hash);
CREATE UNIQUE INDEX IF NOT EXISTS idx_sessions_title_unique ON sessions(profile, title) WHERE title IS NOT NULL;
` +
	// idx_sessions_project_id finds the sessions in each project, and idx_sessions_tool_names finds the sessions with the same tool names
	`CREATE INDEX IF NOT EXISTS idx_sessions_project_id ON sessions(project_id) WHERE project_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_sessions_tool_names ON sessions(tool_names);
` +
	// idx_sessions_relation keys the sessions on their parent session and their relation, so the store finds the subagents for a few
	// sessions without reading every session
	`CREATE INDEX IF NOT EXISTS ` + relationIndex + ` ON sessions(parent_session_id, relation);
` +
	// idx_sessions_conversation orders the sessions in a conversation the way compression continued that conversation
	`CREATE INDEX IF NOT EXISTS idx_sessions_conversation ON sessions(conversation_id, started_at);
` +
	// idx_sessions_owner finds the sessions that each process runs
	`CREATE INDEX IF NOT EXISTS idx_sessions_owner ON sessions(owner) WHERE owner <> '';
` +
	`CREATE INDEX IF NOT EXISTS idx_messages_session ON messages(session_id, id);
CREATE INDEX IF NOT EXISTS idx_messages_session_active ON messages(session_id, active, id);
CREATE INDEX IF NOT EXISTS idx_messages_session_uid ON messages(session_id, message_uid);
` +
	// idx_messages_session_shown keeps the messages for each session in display order, by display slot and then id, with the columns that
	// decide which messages the user sees, so a count of the shown messages reads only the index
	`CREATE INDEX IF NOT EXISTS idx_messages_session_shown ON messages(session_id, COALESCE(display_slot, id), id, model_only, active, compacted);
` +
	// idx_messages_time orders the messages by time. A search scan walks the index newest first or oldest first, so the scan stops once it
	// has found enough messages
	`CREATE INDEX IF NOT EXISTS ` + timeIndex + ` ON messages(timestamp, id);
` +
	// idx_messages_session_time orders the rows in a session by time, and idx_messages_session_state_time orders them by state and then
	// time
	`CREATE INDEX IF NOT EXISTS idx_messages_session_time ON messages(session_id, timestamp);
CREATE INDEX IF NOT EXISTS idx_messages_session_state_time ON messages(session_id, active, timestamp);
` +
	// idx_messages_once finds the result rows that must land once. idx_messages_session_call_uid finds a tool call row by its stable uid in
	// a session. idx_messages_session_archived finds the rows that a compaction or a prune archived.
	// idx_messages_assistant_calls_by_session finds the assistant rows with tool calls. idx_messages_platform_msg_id finds a row by the
	// message id from a chat app
	`CREATE INDEX IF NOT EXISTS idx_messages_once ON messages(once_key) WHERE once_key IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_messages_session_call_uid ON messages(session_id, tool_call_uid) WHERE tool_call_uid IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_messages_session_archived ON messages(session_id) WHERE active = 0 AND compacted = 1;
CREATE INDEX IF NOT EXISTS idx_messages_assistant_calls_by_session ON messages(session_id) WHERE role = 'assistant' AND tool_calls IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_messages_platform_msg_id ON messages(session_id, platform_message_id) WHERE platform_message_id IS NOT NULL;
` +
	// idx_session_model_usage_session and idx_session_model_usage_model find the usage rows for a session and for a model
	`CREATE INDEX IF NOT EXISTS idx_session_model_usage_session ON session_model_usage(session_id);
CREATE INDEX IF NOT EXISTS idx_session_model_usage_model ON session_model_usage(model);
CREATE INDEX IF NOT EXISTS idx_notes_session ON session_notes(session_id, seq);
CREATE INDEX IF NOT EXISTS idx_delegations_session ON session_delegations(session_id, completed_at);
CREATE INDEX IF NOT EXISTS idx_changes_at ON changes(at);
` +
	// sessions_changed_insert, sessions_changed_update, sessions_changed_delete and session_notes_changed record every write to a session
	// row or a session note in changes with the writing process, so watchers in other processes hear which sessions changed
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
	// messages_revision moves transcript_revision for the message's old session and new session, because an in-place edit to any message
	// column moves neither the message count nor the highest id. Kept transcript copies key on those three values
	`
CREATE TRIGGER IF NOT EXISTS messages_revision AFTER UPDATE ON messages
BEGIN
	UPDATE sessions SET transcript_revision = transcript_revision + 1 WHERE id IN (old.session_id, new.session_id);
END;
` +
	// messages_stored_insert, messages_stored_delete and messages_stored_move count every message that a session stores, including
	// rewound and folded messages, so the store reports its size without counting the messages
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

// goalKey is the model settings key for the goal that a session keeps. keyIndexes makes the index of the sessions holding it first among the
// key indexes, and continueTx hands the goal over under it
const goalKey = "_goal"

// relationIndex is the name for the session index by parent session
const relationIndex = "idx_sessions_relation"

// timeIndex is the name for the message index by time
const timeIndex = "idx_messages_time"

// storedInsert, storedDelete and storedMove are the triggers that count the messages each session stores. When a file lacks any of these
// triggers, the store counts the stored messages again after it makes the triggers
const (
	storedInsert = "messages_stored_insert"
	storedDelete = "messages_stored_delete"
	storedMove   = "messages_stored_move"
)

// recountStored counts the stored messages for every session again, including a session with no messages
const recountStored = `UPDATE sessions SET stored_messages = (SELECT COUNT(*) FROM messages m WHERE m.session_id = sessions.id)`

// tableFragments lists, in run order, the schema fragments that make the session database tables with their indexes and triggers
var tableFragments = []string{schema, authoritySchema, coordinationSchema, workersSchema, gatewaySchema, displaySchema, housekeepingSchema}

// searchFragments lists, in run order, the schema fragments that make the word, trigram and bigram search indexes
var searchFragments = []string{ftsSchema, trigramSchema, bigramSchema}

// declare reads the session database shape from the statements in every schema fragment, the index of each model settings key that
// keyIndexes makes for keys, the goal's first, and the search indexes. It registers the bigram index function with the driver first,
// because the bigram index statements call that function
func declare(ctx context.Context, keys ...string) (*sqlitex.Schema, error) {
	if err := registerFunctions(); err != nil {
		return nil, err
	}
	return sqlitex.Declare(ctx, slices.Concat(tableFragments, keyIndexes(keys...), searchFragments)...)
}

// shadowSuffixes lists the FTS5 data table suffixes, which follow the index name and an underscore
var shadowSuffixes = []string{"content", "data", "docsize", "idx", "config"}

// dropOrphanShadows drops the leftover FTS5 data tables for every given search index that has lost its index table, and returns the
// repaired indexes in the given order. The sqlite3 .recover command copies the FTS5 data tables but not the index table, and a later CREATE
// VIRTUAL TABLE then fails because its data tables already exist. The store drops only the exact data table names for an index, so the
// word index never reaches the trigram tables, and an index with a live index table keeps its data tables. The caller makes each repaired
// index again and fills it from the stored messages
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
			Msg("Dropped leftover search index tables without their index table. The store makes the index again from the stored messages")
		repaired = append(repaired, family)
	}
	return repaired, nil
}
