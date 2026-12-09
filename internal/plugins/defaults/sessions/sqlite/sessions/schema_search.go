package sessions

import (
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// trigramExcluded lists the session sources that the trigram index leaves out. These sources are automation, and users rarely search their
// text in other scripts
var trigramExcluded = []string{"cron", "subagent"}

// ftsSchema makes the word index over the message text. The index reads through a view that cuts tool output to the indexed start, and
// triggers keep the index in step with the messages
var ftsSchema = ftsBody + ftsTriggers

// ftsBody makes the view and the table for the word index
var ftsBody = `
CREATE VIEW IF NOT EXISTS messages_fts_src AS
	SELECT id,
		CASE WHEN role = 'tool' THEN substr(COALESCE(content, ''), 1, ` + strconv.Itoa(sessions.ToolContentPrefix) + `) ELSE content END AS content,
		tool_name, tool_calls
	FROM messages;

CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
	content,
	tool_name,
	tool_calls,
	content='messages_fts_src',
	content_rowid='id'
);
`

// untouched returns the SQL condition that reports whether the index triggers keep the message with the given id in step. The condition
// matches an id past the range that a running backfill indexes, and an id that the backfill already indexed. With no backfill running,
// the condition matches every message
func untouched(prefix, id string) string {
	return "(" + id + " > COALESCE((SELECT CAST(value AS INTEGER) FROM state_meta WHERE key = '" + prefix + "_high_water'), -1) OR " + id +
		" <= COALESCE((SELECT CAST(value AS INTEGER) FROM state_meta WHERE key = '" + prefix + "_progress'), -1))"
}

// ftsTriggers makes the triggers that keep the word index in step with the messages
var ftsTriggers = `
CREATE TRIGGER IF NOT EXISTS messages_fts_insert AFTER INSERT ON messages WHEN ` + untouched(wordBackfill, "new.id") + ` BEGIN
	INSERT INTO messages_fts(rowid, content, tool_name, tool_calls) VALUES (new.id,
		CASE WHEN new.role = 'tool' THEN substr(COALESCE(new.content, ''), 1, ` + strconv.Itoa(sessions.ToolContentPrefix) + `) ELSE new.content END, new.tool_name, new.tool_calls);
END;

CREATE TRIGGER IF NOT EXISTS messages_fts_delete AFTER DELETE ON messages WHEN ` + untouched(wordBackfill, "old.id") + ` BEGIN
	INSERT INTO messages_fts(messages_fts, rowid, content, tool_name, tool_calls) VALUES ('delete', old.id,
		CASE WHEN old.role = 'tool' THEN substr(COALESCE(old.content, ''), 1, ` + strconv.Itoa(sessions.ToolContentPrefix) + `) ELSE old.content END, old.tool_name, old.tool_calls);
END;

CREATE TRIGGER IF NOT EXISTS messages_fts_update AFTER UPDATE OF content, tool_name, tool_calls, role ON messages
WHEN (old.content IS NOT new.content OR old.tool_name IS NOT new.tool_name OR old.tool_calls IS NOT new.tool_calls OR old.role IS NOT new.role)
	AND ` + untouched(wordBackfill, "old.id") + `
BEGIN
	INSERT INTO messages_fts(messages_fts, rowid, content, tool_name, tool_calls) VALUES ('delete', old.id,
		CASE WHEN old.role = 'tool' THEN substr(COALESCE(old.content, ''), 1, ` + strconv.Itoa(sessions.ToolContentPrefix) + `) ELSE old.content END, old.tool_name, old.tool_calls);
	INSERT INTO messages_fts(rowid, content, tool_name, tool_calls) VALUES (new.id,
		CASE WHEN new.role = 'tool' THEN substr(COALESCE(new.content, ''), 1, ` + strconv.Itoa(sessions.ToolContentPrefix) + `) ELSE new.content END, new.tool_name, new.tool_calls);
END;
`

// trigramSessions returns the SQL condition for the sessions with messages in the trigram index, over the given sessions alias
func trigramSessions(alias string) string {
	return alias + ".source NOT IN ('" + strings.Join(trigramExcluded, "', '") + "')"
}

// trigramSchema makes the index over three-character runs, which finds Chinese, Japanese and Korean words that the word index cannot split
var trigramSchema = trigramBody + trigramTriggers

// trigramBody makes the view and the table for the trigram index
var trigramBody = `
CREATE VIEW IF NOT EXISTS messages_fts_trigram_src AS
	SELECT m.id, m.content, m.tool_name
	FROM messages AS m JOIN sessions AS s ON s.id = m.session_id
	WHERE m.role <> 'tool' AND ` + trigramSessions("s") + `;

CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts_trigram USING fts5(
	content,
	tool_name,
	content='messages_fts_trigram_src',
	content_rowid='id',
	tokenize='trigram'
);
`

// trigramTriggers makes the triggers that keep the trigram index in step with the messages and with the source of their sessions
var trigramTriggers = `
CREATE TRIGGER IF NOT EXISTS messages_fts_trigram_insert AFTER INSERT ON messages
WHEN new.role <> 'tool' AND EXISTS (SELECT 1 FROM sessions s WHERE s.id = new.session_id AND ` + trigramSessions("s") + `)
	AND ` + untouched(trigramBackfill, "new.id") + `
BEGIN
	INSERT INTO messages_fts_trigram(rowid, content, tool_name) VALUES (new.id, new.content, new.tool_name);
END;

CREATE TRIGGER IF NOT EXISTS messages_fts_trigram_delete AFTER DELETE ON messages
WHEN old.role <> 'tool' AND EXISTS (SELECT 1 FROM sessions s WHERE s.id = old.session_id AND ` + trigramSessions("s") + `)
	AND ` + untouched(trigramBackfill, "old.id") + `
BEGIN
	INSERT INTO messages_fts_trigram(messages_fts_trigram, rowid, content, tool_name) VALUES ('delete', old.id, old.content, old.tool_name);
END;

CREATE TRIGGER IF NOT EXISTS messages_fts_trigram_update AFTER UPDATE OF content, tool_name, role ON messages
WHEN (old.content IS NOT new.content OR old.tool_name IS NOT new.tool_name OR old.role IS NOT new.role) AND ` + untouched(trigramBackfill, "old.id") + `
BEGIN
	INSERT INTO messages_fts_trigram(messages_fts_trigram, rowid, content, tool_name)
		SELECT 'delete', old.id, old.content, old.tool_name
		WHERE old.role <> 'tool' AND EXISTS (SELECT 1 FROM sessions s WHERE s.id = old.session_id AND ` + trigramSessions("s") + `);
	INSERT INTO messages_fts_trigram(rowid, content, tool_name)
		SELECT new.id, new.content, new.tool_name
		WHERE new.role <> 'tool' AND EXISTS (SELECT 1 FROM sessions s WHERE s.id = new.session_id AND ` + trigramSessions("s") + `);
END;
` +
	// The source trigger moves the rows of a session whose source moves into or out of trigramExcluded, which the view then reads the
	// other way: the rows the index holds leave it, or the rows of a session that joins the indexed sessions enter it. A usage report
	// fills the source of a session that had none, and of its compression ancestors (stampSource), so a session with stored messages can
	// cross the line. A row a running backfill has yet to reach is left to the backfill, which reads the view as it is then
	`
CREATE TRIGGER IF NOT EXISTS ` + trigramSourceTrigger + ` AFTER UPDATE OF source ON sessions
WHEN (` + trigramSessions("old") + `) IS NOT (` + trigramSessions("new") + `)
BEGIN
	INSERT INTO messages_fts_trigram(messages_fts_trigram, rowid, content, tool_name)
		SELECT 'delete', m.id, m.content, m.tool_name FROM messages m
		WHERE m.session_id = old.id AND m.role <> 'tool' AND ` + trigramSessions("old") + ` AND ` + untouched(trigramBackfill, "m.id") + `;
	INSERT INTO messages_fts_trigram(rowid, content, tool_name)
		SELECT m.id, m.content, m.tool_name FROM messages m
		WHERE m.session_id = new.id AND m.role <> 'tool' AND ` + trigramSessions("new") + ` AND ` + untouched(trigramBackfill, "m.id") + `;
END;
`

// trigramSourceTrigger is the trigger on sessions that keeps the trigram index in step with a session whose source moves into or out of
// trigramExcluded. It is the one search index trigger that is not on messages, so the trigram index names it among its triggers beside
// the three that every index has
const trigramSourceTrigger = "messages_fts_trigram_source"

// bigramSchema makes the bigram index over the overlapping letter pairs in Chinese, Japanese and Korean words, like the bigram index in
// alpha. The index covers the message text outside tool output, and the store's own function splits each Chinese, Japanese or Korean run
// in that text into its pairs. A search then finds a word with two or more letters at any place in a run, in every session
var bigramSchema = bigramBody + bigramTriggers

// bigramBody makes the view and the table for the bigram index
var bigramBody = `
CREATE VIEW IF NOT EXISTS messages_fts_cjk_src AS
	SELECT id, ` + bigramFunction + `(content) AS content, tool_name, ` + bigramFunction + `(tool_calls) AS tool_calls
	FROM messages
	WHERE role <> 'tool';

CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts_cjk USING fts5(
	content,
	tool_name,
	tool_calls,
	content='messages_fts_cjk_src',
	content_rowid='id'
);
`

// bigramTriggers makes the triggers that keep the bigram index in step with the messages
var bigramTriggers = `
CREATE TRIGGER IF NOT EXISTS messages_fts_cjk_insert AFTER INSERT ON messages
WHEN new.role <> 'tool' AND ` + untouched(bigramBackfill, "new.id") + `
BEGIN
	INSERT INTO messages_fts_cjk(rowid, content, tool_name, tool_calls)
		VALUES (new.id, ` + bigramFunction + `(new.content), new.tool_name, ` + bigramFunction + `(new.tool_calls));
END;

CREATE TRIGGER IF NOT EXISTS messages_fts_cjk_delete AFTER DELETE ON messages
WHEN old.role <> 'tool' AND ` + untouched(bigramBackfill, "old.id") + `
BEGIN
	INSERT INTO messages_fts_cjk(messages_fts_cjk, rowid, content, tool_name, tool_calls)
		VALUES ('delete', old.id, ` + bigramFunction + `(old.content), old.tool_name, ` + bigramFunction + `(old.tool_calls));
END;

CREATE TRIGGER IF NOT EXISTS messages_fts_cjk_update AFTER UPDATE OF content, tool_name, tool_calls, role ON messages
WHEN (old.content IS NOT new.content OR old.tool_name IS NOT new.tool_name OR old.tool_calls IS NOT new.tool_calls OR old.role IS NOT new.role)
	AND ` + untouched(bigramBackfill, "old.id") + `
BEGIN
	INSERT INTO messages_fts_cjk(messages_fts_cjk, rowid, content, tool_name, tool_calls)
		SELECT 'delete', old.id, ` + bigramFunction + `(old.content), old.tool_name, ` + bigramFunction + `(old.tool_calls)
		WHERE old.role <> 'tool';
	INSERT INTO messages_fts_cjk(rowid, content, tool_name, tool_calls)
		SELECT new.id, ` + bigramFunction + `(new.content), new.tool_name, ` + bigramFunction + `(new.tool_calls)
		WHERE new.role <> 'tool';
END;
`

// indexTriggers lists the triggers that keep the search indexes in step. The store drops them when it finds an index damaged, so writes
// continue while search scans instead
var indexTriggers = slices.Concat(wordIndex.triggerNames(), trigramIndex.triggerNames(), bigramIndex.triggerNames())
