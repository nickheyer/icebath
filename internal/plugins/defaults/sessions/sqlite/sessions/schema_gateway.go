package sessions

// gatewaySchema makes the chat app tables with their indexes: routes, cleanup streaks, the final replies owed to chats, and the topics
// that chats run for sessions. gateway_routing keeps the routing entry for each chat key in a scope
const gatewaySchema = `
CREATE TABLE IF NOT EXISTS gateway_routing (
	scope TEXT NOT NULL DEFAULT '',
	session_key TEXT NOT NULL,
	entry_json TEXT NOT NULL,
	updated_at REAL NOT NULL,
	PRIMARY KEY (scope, session_key)
);
` +
	// gateway_hygiene_state counts the cleanup failures in a row for each chat key
	`
CREATE TABLE IF NOT EXISTS gateway_hygiene_state (
	session_key TEXT PRIMARY KEY,
	failure_streak INTEGER NOT NULL DEFAULT 0
);
` +
	// idx_routing_session finds the routes by the session id in each entry, so deleting a session drops its routes and the search for
	// unbound sessions leaves them out. An entry that is not JSON fails its write here, because the routing contract takes JSON entries
	// only
	`CREATE INDEX IF NOT EXISTS idx_routing_session ON gateway_routing(json_extract(entry_json, '$.session_id'), scope);
` +
	// delivery_obligations keeps the final replies owed to chats. A reply is recorded before it is sent, so a reply that a crash or a
	// refused send lost is sent again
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
	// idx_obligations_state finds the replies by state and chat app, so a sweep reads only the replies still owed
	`CREATE INDEX IF NOT EXISTS idx_obligations_state ON delivery_obligations(state, platform);
` +
	// telegram_topic_modes keeps the chats in a chat app that run one topic for each session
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
	// telegram_topic_bindings binds each topic in such a chat to one session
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
	// idx_topic_bindings_session keeps one topic for each session
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_topic_bindings_session ON telegram_topic_bindings(session_id);
` +
	// idx_topic_bindings_user finds the topics that each user opened in a chat
	`CREATE INDEX IF NOT EXISTS idx_topic_bindings_user ON telegram_topic_bindings(profile, user_id, chat_id);
`
