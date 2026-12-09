package sessions

// displaySchema is the schema fragment for the display page index, the message reactions and the conversation generations. The page index
// and the display_slot column in messages make the whole display index, and no trigger writes the slot, because the statement that inserts
// a row writes it once. idx_messages_display_page orders the rows that a user sees by message slot, with the active row and then the
// newest id first at each slot, so a page takes the first row at each slot
const displaySchema = `
CREATE INDEX IF NOT EXISTS idx_messages_display_page ON messages(session_id, COALESCE(display_slot, id), active DESC, id DESC)
	WHERE (active = 1 OR compacted = 1) AND model_only = 0;
` +
	// message_reactions keeps one reaction for each author and message, apart from the message rows, so a reaction never moves the
	// transcript revision. A reaction an author took back stays as the author's row with an empty emoji, written under a new seq and seen,
	// so the reaction tally ConversationMark adds to the revision only goes up; every read leaves those rows out. idx_reactions_unseen
	// finds the reactions in a session that an author has not seen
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
	// conversation_generations keeps the generation for each chat conversation. A generation only goes up and the store never deletes its
	// row, so icebath never gives out a retired prompt cache scope again
	`
CREATE TABLE IF NOT EXISTS conversation_generations (
	source TEXT NOT NULL,
	session_key TEXT NOT NULL,
	generation INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (source, session_key)
);
`
