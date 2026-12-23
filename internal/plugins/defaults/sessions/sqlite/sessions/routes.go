package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"sync"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// Routing index SQL and chat peer queries. Routing entries store the target
// session ID under sessions.RouteSessionField; retired targets are dropped on
// delete and skipped on save.

const (
	// routeNamed extracts the target session ID from entry_json (indexed by idx_routing_session).
	routeNamed = `json_extract(entry_json, '$.` + sessions.RouteSessionField + `')`
	// routeNamesText checks that the routing entry's target session field is a JSON string.
	routeNamesText = `json_type(entry_json, '$.` + sessions.RouteSessionField + `') = 'text'`
	// namedDelete and namedCount delete or count routing rows targeting any ID in the bound JSON array.
	namedDelete = `DELETE FROM gateway_routing WHERE ` + routeNamed + ` IN (SELECT value FROM json_each(?)) AND ` + routeNamesText
	namedCount  = `SELECT COUNT(*) FROM gateway_routing WHERE ` + routeNamed + ` IN (SELECT value FROM json_each(?)) AND ` + routeNamesText
	// saveBatch limits routes per SQL statement during full-scope replacement.
	saveBatch = 5000
	// routeDepth limits JSON nesting depth to match SQLite's expression evaluation limit for idx_routing_session.
	routeDepth = 1000
)

const (
	// batchKey and batchEntry extract the chat key and entry JSON from a batch item.
	batchKey   = `json_extract(w.value, '$.key')`
	batchEntry = `json_extract(w.value, '$.entry')`
	// batchRetired returns a JSON array of keys in the bound batch targeting sessions with active retirement markers.
	batchRetired = `SELECT json_group_array(` + batchKey + `) FROM json_each(?) w WHERE json_type(` + batchEntry + `, '$.` +
		sessions.RouteSessionField + `') = 'text' AND EXISTS (SELECT 1 FROM retired_sessions r WHERE r.session_id = json_extract(` +
		batchEntry + `, '$.` + sessions.RouteSessionField + `') AND (r.expires = 0 OR r.retired_at > ?))`
	// saveDelete removes routes in scope that are absent from the save or target retired sessions.
	saveDelete = `DELETE FROM gateway_routing WHERE scope = ?
		AND (session_key NOT IN (SELECT value FROM json_each(?)) OR session_key IN (SELECT value FROM json_each(?)))`
	// saveUpsert inserts or updates non-retired batch routes, leaving unchanged rows untouched.
	saveUpsert = `INSERT INTO gateway_routing (scope, session_key, entry_json, updated_at)
		SELECT ?1, ` + batchKey + `, ` + batchEntry + `, ?2 FROM json_each(?3) w WHERE ` + batchKey + ` NOT IN (SELECT value FROM json_each(?4))
		ON CONFLICT (scope, session_key) DO UPDATE SET entry_json = excluded.entry_json, updated_at = excluded.updated_at
		WHERE gateway_routing.entry_json IS NOT excluded.entry_json`
)

// routeBatches splits sorted keys and entries into JSON arrays of at most size items.
func routeBatches(keys []string, entries map[string]string, size int) ([]string, error) {
	type route struct {
		Key   string `json:"key"`
		Entry string `json:"entry"`
	}
	var batches []string
	for start := 0; start < len(keys); start += size {
		batch := make([]route, 0, min(size, len(keys)-start))
		for _, key := range keys[start:min(start+size, len(keys))] {
			batch = append(batch, route{Key: key, Entry: entries[key]})
		}
		encoded, err := json.Marshal(batch)
		if err != nil {
			return nil, err
		}
		batches = append(batches, string(encoded))
	}
	return batches, nil
}

// entryJSON rejects entries that are not valid UTF-8 JSON or exceed routeDepth nesting.
func entryJSON(entry string) error {
	if utf8.ValidString(entry) && json.Valid([]byte(entry)) && entryNesting(entry) <= routeDepth {
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, "entry_json", "routing entry must be valid JSON")
}

// entryNesting returns the maximum array/object nesting depth in valid JSON.
func entryNesting(entry string) int {
	depth, deepest, quoted, escaped := 0, 0, false, false
	for i := 0; i < len(entry); i++ {
		switch c := entry[i]; {
		case escaped:
			escaped = false
		case quoted:
			escaped, quoted = c == '\\', c != '"'
		case c == '"':
			quoted = true
		case c == '[' || c == '{':
			depth++
			deepest = max(deepest, depth)
		case c == ']' || c == '}':
			depth--
		}
	}
	return deepest
}

// entrySession extracts the string session ID from entry, or "" if absent or non-string.
func entrySession(ctx context.Context, q querier, entry string) (string, error) {
	var named sql.NullString
	err := q.QueryRowContext(ctx, `SELECT CASE WHEN json_type(?1, '$.`+sessions.RouteSessionField+`') = 'text' THEN json_extract(?1, '$.`+
		sessions.RouteSessionField+`') END`, entry).Scan(&named)
	return named.String, err
}

// entryRetired validates entry as JSON and reports whether its target session has an active retirement marker.
func entryRetired(ctx context.Context, q querier, entry string) (bool, error) {
	if err := entryJSON(entry); err != nil {
		return false, err
	}
	session, err := entrySession(ctx, q, entry)
	if err != nil || session == "" {
		return false, err
	}
	return retiredIn(ctx, q, session)
}

// dropRoutes deletes all routing rows inside tx that reference any ID in ids and returns the deleted count.
func dropRoutes(ctx context.Context, tx *sql.Tx, ids []string) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	listed, err := json.Marshal(ids)
	if err != nil {
		return 0, err
	}
	return rowsChanged(ctx, tx, namedDelete, string(listed))
}

// routesNaming counts routing rows across all scopes that reference any ID in ids.
func routesNaming(ctx context.Context, q querier, ids []string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	listed, err := json.Marshal(ids)
	if err != nil {
		return 0, err
	}
	var count int
	err = q.QueryRowContext(ctx, namedCount, string(listed)).Scan(&count)
	return count, err
}

// routeFor returns the most recently updated JSON object entry targeting session across all scopes, or nil.
func routeFor(ctx context.Context, q querier, session string) (map[string]any, error) {
	rows, err := q.QueryContext(ctx, `SELECT entry_json FROM gateway_routing WHERE `+routeNamed+` = ? AND `+routeNamesText+`
		ORDER BY updated_at DESC, scope, session_key`, session)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return nil, err
		}
		var entry map[string]any
		if json.Unmarshal([]byte(text), &entry) == nil && entry != nil {
			return entry, nil
		}
	}
	return nil, rows.Err()
}

// Chat peer SQL helpers. Valid timestamps are bounded by routeTimes to ignore corrupt or non-numeric values.

const (
	// routeTimes restricts recency timestamps to valid epoch seconds (0 to 4.2e9).
	routeTimes = `BETWEEN 0.0 AND 4200000000.0`
	// resetEnds lists end reasons that start a new conversation and fence older peer sessions.
	resetEnds = `'` + sessions.EndReset + `', '` + sessions.EndSwitch + `', '` + sessions.EndIdle + `', '` + sessions.EndDaily + `', '` +
		sessions.EndSuspended + `', '` + sessions.EndResumeExpired + `'`
	// handoffOwned matches sessions transferred to a chat app by a completed handoff.
	handoffOwned = `s.handoff_state = '` + string(authority.HandoffCompleted) + `'`
	// hasMessages matches sessions with a positive message_count or at least one stored message row.
	hasMessages = `(s.message_count > 0 OR EXISTS (SELECT 1 FROM messages WHERE messages.session_id = s.id))`
)

// surfaceOf returns SQL selecting alias.surface if non-empty, or alias.source otherwise.
func surfaceOf(alias string) string {
	return `COALESCE(NULLIF(` + alias + `.surface, ''), ` + alias + `.source)`
}

// inWindow returns expr if within routeTimes, or NULL otherwise.
func inWindow(expr string) string {
	return `(SELECT win.v FROM (SELECT ` + expr + ` AS v) win WHERE win.v ` + routeTimes + `)`
}

// freshest returns SQL for a session's latest trusted timestamp across last_activity_at, message timestamps (via idx_messages_session_time), and started_at.
func freshest(activity, id, started string) string {
	newest := `(SELECT MAX(act_m.timestamp) FROM messages act_m INDEXED BY idx_messages_session_time WHERE act_m.session_id = ` + id +
		` AND act_m.timestamp ` + routeTimes + `)`
	return `COALESCE((SELECT MAX(act_v.v) FROM (SELECT ` + activity + ` AS v UNION ALL SELECT ` + newest + `) act_v WHERE act_v.v ` +
		routeTimes + `), ` + inWindow(started) + `)`
}

// lastActive returns SQL for the latest trusted timestamp of session alias.
func lastActive(alias string) string {
	return freshest(alias+`.last_activity_at`, alias+`.id`, alias+`.started_at`)
}

// resetMarked matches sessions with resetMarker set in model_config.
func resetMarked(alias string) string {
	return `(CASE WHEN json_valid(` + alias + `.model_config) THEN json_extract(` + alias + `.model_config, '$.` + resetMarker +
		`') END IS NOT NULL)`
}

// chatAdopted matches sessions explicitly adopted onto a chat via ChatAdoptedKey.
func chatAdopted(alias string) string {
	return `(CASE WHEN json_valid(` + alias + `.model_config) THEN json_extract(` + alias + `.model_config, '$.` + sessions.ChatAdoptedKey +
		`') END IS NOT NULL)`
}

// delegateChild matches subagent sessions unless claimed by a local reset or chat adoption. The DelegateFromKey lineage marker counts too,
// because a compression continuation of a subagent's session keeps it while taking the continuation relation and the parent's source.
func delegateChild(alias string) string {
	return `((` + alias + `.relation = '` + sessions.RelationSubagent + `' OR ` + alias + `.source = '` + sessions.SourceSubagent + `'
		OR COALESCE(CASE WHEN json_valid(` + alias + `.model_config) THEN json_extract(` + alias + `.model_config, '$.` +
		sessions.DelegateFromKey + `') END, '') <> '')
		AND NOT ` + resetMarked(alias) + ` AND NOT ` + chatAdopted(alias) + `)`
}

// compressionAncestry returns the recursive CTE compression_lineage from a session
// up through compression-ended continuation ancestors (capped at sessions.ChainLimit).
var compressionAncestry = sync.OnceValue(func() string {
	return `WITH RECURSIVE compression_lineage(id) AS (
	SELECT ?
	UNION
	SELECT parent.id FROM compression_lineage lineage JOIN sessions child ON child.id = lineage.id
		JOIN sessions parent ON parent.id = child.parent_session_id
		WHERE parent.end_reason = '` + sessions.EndCompression + `' AND child.relation = '` + sessions.RelationContinuation + `'
	LIMIT ` + strconv.Itoa(sessions.ChainLimit) + `
)`
})

// peerHead selects session columns followed by hasMessages for peer lookup queries.
const peerHead = `SELECT ` + columns + `, ` + hasMessages + ` FROM sessions s WHERE `

// peerOpen matches open or handoff-owned sessions; peerFence excludes sessions superseded by a newer reset on the same key.
const (
	peerOpen  = `(s.ended_at IS NULL OR ` + handoffOwned + `)`
	peerFence = `NOT EXISTS (SELECT 1 FROM sessions b WHERE b.profile = s.profile AND b.session_key = s.session_key
		AND ` + `COALESCE(NULLIF(b.surface, ''), b.source) = COALESCE(NULLIF(s.surface, ''), s.source) AND b.ended_at IS NOT NULL
		AND b.end_reason IN (` + resetEnds + `) AND b.ended_at > COALESCE(s.last_activity_at, s.started_at))`
)

// peerByKey returns the query selecting the latest resumable session for (profile, session_key, surface), preferring sessions with
// messages.
var peerByKey = sync.OnceValue(func() string {
	return peerHead + `s.profile = ?1 AND s.session_key = ?2 AND ` + surfaceOf("s") + ` = ?3 AND NOT ` + delegateChild("s") + `
	AND ` + peerOpen + ` AND ` + peerFence + `
	ORDER BY ` + hasMessages + ` DESC, COALESCE(s.last_activity_at, s.started_at) DESC, s.started_at DESC, s.id DESC LIMIT 1`
})

// peerByTuple returns the query selecting the latest resumable session with messages matching (profile, surface, user_id, chat_id,
// chat_type, thread_id).
var peerByTuple = sync.OnceValue(func() string {
	return peerHead + `s.profile = ?1 AND ` + surfaceOf("s") + ` = ?2 AND COALESCE(s.user_id, '') = ?3
	AND COALESCE(s.chat_id, '') = ?4 AND COALESCE(s.chat_type, '') = ?5 AND COALESCE(s.thread_id, '') = ?6 AND NOT ` + delegateChild("s") + `
	AND ` + peerOpen + ` AND ` + hasMessages + `
	AND NOT EXISTS (SELECT 1 FROM sessions b WHERE b.profile = s.profile AND ` + surfaceOf("b") + ` = ` + surfaceOf("s") + `
		AND COALESCE(b.user_id, '') = COALESCE(s.user_id, '') AND COALESCE(b.chat_id, '') = COALESCE(s.chat_id, '')
		AND COALESCE(b.chat_type, '') = COALESCE(s.chat_type, '') AND COALESCE(b.thread_id, '') = COALESCE(s.thread_id, '')
		AND b.ended_at IS NOT NULL AND b.end_reason IN (` + resetEnds + `) AND b.ended_at > COALESCE(s.last_activity_at, s.started_at))
	ORDER BY COALESCE(s.last_activity_at, s.started_at) DESC, s.started_at DESC, s.id DESC LIMIT 1`
})

// orphansSQL returns the query selecting unkeyed sessions with messages (excluding subagents, branches, forks, and spawned tasks
// unless reset-owned), ordered oldest first.
var orphansSQL = sync.OnceValue(func() string {
	return `SELECT o.id, ` + surfaceOf("o") + `, COALESCE(o.user_id, ''), o.started_at, COALESCE(o.parent_session_id, ''), o.profile,
	` + lastActive("o") + `, (SELECT COUNT(*) FROM messages m WHERE m.session_id = o.id)
	FROM sessions o WHERE (?1 = '' OR o.profile = ?1) AND COALESCE(o.session_key, '') = ''
	AND EXISTS (SELECT 1 FROM messages m WHERE m.session_id = o.id)
	AND o.relation NOT IN ('` + sessions.RelationBranch + `', '` + sessions.RelationSubagent + `', '` + sessions.RelationFork + `', '` +
		sessions.RelationSpawned + `') AND (o.source <> '` + sessions.SourceSubagent + `' OR ` + resetMarked("o") + `)
	AND NOT EXISTS (SELECT 1 FROM sessions r WHERE r.id = o.conversation_id AND r.relation IN ('` + sessions.RelationSubagent + `', '` +
		sessions.RelationFork + `', '` + sessions.RelationSpawned + `'))
	ORDER BY o.started_at, o.id`
})

// donorColumns selects the session metadata fields copied during orphan adoption.
const donorColumns = `d.id, d.session_key, COALESCE(d.chat_id, ''), COALESCE(d.chat_type, ''), COALESCE(d.thread_id, ''),
	COALESCE(d.user_id, ''), COALESCE(d.origin_json, ''), COALESCE(d.display_name, ''), COALESCE(d.end_reason, '')`

// lineageDonor selects the keyed parent session of an orphan matching surface and profile.
const lineageDonor = `SELECT ` + donorColumns + ` FROM sessions d WHERE d.id = ?1 AND COALESCE(d.session_key, '') <> ''
	AND COALESCE(NULLIF(d.surface, ''), d.source) = ?2 AND d.profile = ?3`

// contiguityDonors returns the query selecting up to two recent keyed sessions matching surface, profile, and compatible user_id
// before the orphan's activity window.
var contiguityDonors = sync.OnceValue(func() string {
	return `SELECT ` + donorColumns + `, ` + lastActive("d") + ` AS active FROM sessions d
	WHERE COALESCE(d.session_key, '') <> '' AND d.id <> ?1 AND ` + surfaceOf("d") + ` = ?2
	AND (COALESCE(d.user_id, '') = '' OR ?3 = '' OR d.user_id = ?3)
	AND ` + lastActive("d") + ` BETWEEN ?4 AND ?5 AND ` + lastActive("d") + ` < ?6 AND d.profile = ?7
	ORDER BY active DESC, d.id DESC LIMIT 2`
})
