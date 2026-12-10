package sessions

// displaySchema defines the display page index, message_reactions, and conversation_generations.
// idx_messages_display_page orders visible rows by display slot, placing active rows and newer IDs first per slot.
const displaySchema = `
CREATE INDEX IF NOT EXISTS idx_messages_display_page ON messages(session_id, COALESCE(display_slot, id), active DESC, id DESC)
	WHERE (active = 1 OR compacted = 1) AND model_only = 0;
` +
	// message_reactions stores one reaction per (message_id, author) separate from messages so reactions do not advance transcript_revision.
	// Removed reactions stay as rows with an empty emoji and a new seq so reaction tallies remain monotonic; idx_reactions_unseen indexes unread reactions.
	`
CREATE TABLE IF NOT EXISTS message_reactions (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	message_id INTEGER NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
	session_id TEXT NOT NULL,
	author TEXT NOT NULL,
	emoji TEXT NOT NULL,
	at REAL NOT NULL,
	seen INTEGER NOT NULL DEFAULT 0,
	UNIQUE (message_id, author)
);
CREATE INDEX IF NOT EXISTS idx_reactions_unseen ON message_reactions(session_id, author) WHERE seen = 0;
` +
	// conversation_generations tracks monotonic prompt-cache generations per (source, session_key) and is never deleted.
	`
CREATE TABLE IF NOT EXISTS conversation_generations (
	source TEXT NOT NULL,
	session_key TEXT NOT NULL,
	generation INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (source, session_key)
);
`
