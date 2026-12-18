package sessions

import (
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// trigramExcluded lists automated session sources omitted from the trigram search index.
var trigramExcluded = []string{"cron", "subagent"}

// ftsSchema returns the FTS5 word index view, virtual table (with truncated tool output), and sync triggers.
var ftsSchema = sync.OnceValue(func() string { return ftsBody() + ftsTriggers() })

// ftsBody returns the backing view and FTS5 table for word search.
var ftsBody = sync.OnceValue(func() string {
	return `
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
})

// untouched returns a SQL predicate matching message IDs handled by index triggers
// (above any active backfill high-water mark or already at or below its progress).
func untouched(prefix, id string) string {
	return "(" + id + " > COALESCE((SELECT CAST(value AS INTEGER) FROM state_meta WHERE key = '" + prefix + "_high_water'), -1) OR " + id +
		" <= COALESCE((SELECT CAST(value AS INTEGER) FROM state_meta WHERE key = '" + prefix + "_progress'), -1))"
}

// ftsTriggers returns the triggers synchronizing messages with messages_fts.
var ftsTriggers = sync.OnceValue(func() string {
	return `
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
})

// trigramSessions returns a SQL predicate matching sessions included in the trigram index.
func trigramSessions(alias string) string {
	return alias + ".source NOT IN ('" + strings.Join(trigramExcluded, "', '") + "')"
}

// trigramSchema returns the FTS5 trigram index for CJK and substring matching.
var trigramSchema = sync.OnceValue(func() string { return trigramBody() + trigramTriggers() })

// trigramBody returns the backing view and FTS5 table for trigram search.
var trigramBody = sync.OnceValue(func() string {
	return `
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
})

// trigramTriggers returns the triggers synchronizing messages and session source changes with messages_fts_trigram.
var trigramTriggers = sync.OnceValue(func() string {
	return `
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
		// Sync trigram index entries when a session's source crosses the trigramExcluded boundary (skipping rows pending backfill).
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
})

// trigramSourceTrigger updates messages_fts_trigram when a session's source enters or leaves trigramExcluded.
const trigramSourceTrigger = "messages_fts_trigram_source"

// bigramSchema returns the FTS5 bigram index over overlapping CJK character pairs for non-tool messages.
var bigramSchema = sync.OnceValue(func() string { return bigramBody + bigramTriggers() })

// bigramBody defines the backing view and FTS5 table for bigram search.
const bigramBody = `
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

// bigramTriggers returns the triggers synchronizing non-tool messages with messages_fts_cjk.
var bigramTriggers = sync.OnceValue(func() string {
	return `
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
})

// indexTriggers returns all search-index triggers, dropped on index corruption so writes continue while search falls back to scans.
var indexTriggers = sync.OnceValue(func() []string {
	return slices.Concat(wordIndex.triggerNames(), trigramIndex.triggerNames(), bigramIndex.triggerNames())
})
