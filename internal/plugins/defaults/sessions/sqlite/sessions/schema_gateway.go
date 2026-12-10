package sessions

// gatewaySchema defines tables and indexes for gateway routing, hygiene streaks, delivery obligations, and Telegram topics.
// gateway_routing stores JSON routing entries keyed by (scope, session_key).
const gatewaySchema = `
CREATE TABLE IF NOT EXISTS gateway_routing (
	scope TEXT NOT NULL DEFAULT '',
	session_key TEXT NOT NULL,
	entry_json TEXT NOT NULL,
	updated_at REAL NOT NULL,
	PRIMARY KEY (scope, session_key)
);
` +
	// gateway_hygiene_state tracks consecutive cleanup failures per session_key.
	`
CREATE TABLE IF NOT EXISTS gateway_hygiene_state (
	session_key TEXT PRIMARY KEY,
	failure_streak INTEGER NOT NULL DEFAULT 0
);
` +
	// idx_routing_session indexes gateway_routing by $.session_id, enforcing valid JSON on every entry.
	`CREATE INDEX IF NOT EXISTS idx_routing_session ON gateway_routing(json_extract(entry_json, '$.session_id'), scope);
` +
	// delivery_obligations persists outbound final replies before sending so crashed or failed deliveries can be retried.
	`
CREATE TABLE IF NOT EXISTS delivery_obligations (
	obligation_id TEXT PRIMARY KEY,
	session_key TEXT NOT NULL,
	platform TEXT NOT NULL,
	chat_id TEXT NOT NULL,
	thread_id TEXT,
	content TEXT NOT NULL,
	state TEXT NOT NULL CHECK (state IN ('pending', 'attempting', 'delivered', 'failed', 'abandoned')),
	attempts INTEGER NOT NULL DEFAULT 0,
	created_at REAL NOT NULL,
	updated_at REAL NOT NULL,
	owner TEXT,
	last_error TEXT,
	profile TEXT NOT NULL DEFAULT 'default'
);
` +
	// idx_obligations_state indexes pending obligations by state and platform.
	`CREATE INDEX IF NOT EXISTS idx_obligations_state ON delivery_obligations(state, platform);
` +
	// telegram_topic_modes tracks per-chat topic mode configuration.
	`
CREATE TABLE IF NOT EXISTS telegram_topic_modes (
	profile TEXT NOT NULL,
	chat_id TEXT NOT NULL,
	user_id TEXT NOT NULL,
	enabled INTEGER NOT NULL DEFAULT 1,
	activated_at REAL NOT NULL,
	updated_at REAL NOT NULL,
	topics_enabled INTEGER,
	users_create_topics INTEGER,
	checked_at REAL,
	intro_message_id TEXT,
	pinned_message_id TEXT,
	PRIMARY KEY (profile, chat_id)
);
` +
	// telegram_topic_bindings maps each Telegram topic thread to a session.
	`
CREATE TABLE IF NOT EXISTS telegram_topic_bindings (
	profile TEXT NOT NULL,
	chat_id TEXT NOT NULL,
	thread_id TEXT NOT NULL,
	user_id TEXT NOT NULL,
	session_key TEXT NOT NULL,
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	managed_mode TEXT NOT NULL DEFAULT 'auto',
	linked_at REAL NOT NULL,
	updated_at REAL NOT NULL,
	PRIMARY KEY (profile, chat_id, thread_id)
);
` +
	// idx_topic_bindings_session enforces at most one topic binding per session.
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_topic_bindings_session ON telegram_topic_bindings(session_id);
` +
	// idx_topic_bindings_user indexes topic bindings by (profile, user_id, chat_id).
	`CREATE INDEX IF NOT EXISTS idx_topic_bindings_user ON telegram_topic_bindings(profile, user_id, chat_id);
`
