package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// The SQL of the routing index and of the chat peers of sessions. A routing entry is the chat app's JSON and names the session its chat
// routes to in the member sessions.RouteSessionField, which is the one member the store reads. A route is retired when the session it
// names carries a live retirement marker, the rule retiredIn reads: one store holds every profile's sessions and routes, so the delete that
// removes a session drops every route that names it in its own transaction, and every later save of such a route is skipped

const (
	// routeNamed is the session that the entry_json column of a routing row names, the expression idx_routing_session keeps
	routeNamed = `json_extract(entry_json, '$.` + sessions.RouteSessionField + `')`
	// routeNamesText holds for a routing row whose entry names its session as text, the only form that names a session
	routeNamesText = `json_type(entry_json, '$.` + sessions.RouteSessionField + `') = 'text'`
	// namedDelete deletes, and namedCount counts, the routing rows in any scope whose entry names as text one of the sessions of the JSON
	// array each binds. Both find the rows through idx_routing_session
	namedDelete = `DELETE FROM gateway_routing WHERE ` + routeNamed + ` IN (SELECT value FROM json_each(?)) AND ` + routeNamesText
	namedCount  = `SELECT COUNT(*) FROM gateway_routing WHERE ` + routeNamed + ` IN (SELECT value FROM json_each(?)) AND ` + routeNamesText
	// saveBatch is how many routes one statement of a whole-scope save carries, so json_each never holds a large index at once while
	// the statement count of a save stays small
	saveBatch = 5000
	// routeDepth is the deepest nesting of arrays and objects that the JSON functions of SQLite read, so the deepest an entry may nest:
	// idx_routing_session reads every entry the table stores
	routeDepth = 1000
)

const (
	// batchKey and batchEntry read the chat key and the entry text of one route of a batch that routeBatches made
	batchKey   = `json_extract(w.value, '$.key')`
	batchEntry = `json_extract(w.value, '$.entry')`
	// batchRetired returns, as one JSON array, the chat keys of the routes of a batch whose entry names a session with a live retirement
	// marker, the marker test of retiredIn. It binds the batch, then the fence horizon
	batchRetired = `SELECT json_group_array(` + batchKey + `) FROM json_each(?) w WHERE json_type(` + batchEntry + `, '$.` +
		sessions.RouteSessionField + `') = 'text' AND EXISTS (SELECT 1 FROM retired_sessions r WHERE r.session_id = json_extract(` +
		batchEntry + `, '$.` + sessions.RouteSessionField + `') AND (r.expires = 0 OR r.retired_at > ?))`
	// saveDelete deletes the routes of the scope that leave it: a chat key the save does not send, and one it sends whose entry is
	// retired. It binds the scope, every sent key and the retired keys, each list a JSON array
	saveDelete = `DELETE FROM gateway_routing WHERE scope = ?
		AND (session_key NOT IN (SELECT value FROM json_each(?)) OR session_key IN (SELECT value FROM json_each(?)))`
	// saveUpsert writes the routes of a batch that are not retired. A route whose entry is unchanged keeps its row and its time. It binds
	// the scope, the save time, the batch and the retired keys
	saveUpsert = `INSERT INTO gateway_routing (scope, session_key, entry_json, updated_at)
		SELECT ?1, ` + batchKey + `, ` + batchEntry + `, ?2 FROM json_each(?3) w WHERE ` + batchKey + ` NOT IN (SELECT value FROM json_each(?4))
		ON CONFLICT (scope, session_key) DO UPDATE SET entry_json = excluded.entry_json, updated_at = excluded.updated_at
		WHERE gateway_routing.entry_json IS NOT excluded.entry_json`
)

// routeBatches returns the routes, chat key to entry, as JSON arrays of at most size routes each, in the order of keys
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

// entryJSON refuses as invalid_params an entry that is not JSON in UTF-8, or nests deeper than routeDepth, which no route may hold, so a
// save writes nothing and a check reads nothing for it. Every route is stored as the exact text it was given, which a text that is not
// UTF-8 could not be, and the session index of the table reads it, which it could not do past routeDepth
func entryJSON(entry string) error {
	if utf8.ValidString(entry) && json.Valid([]byte(entry)) && entryNesting(entry) <= routeDepth {
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, "entry_json", "the routing entry is not JSON the store can read")
}

// entryNesting returns how deep the arrays and objects of the JSON text nest, the outermost one at depth 1. The text is JSON, so its
// quotes alone tell a bracket inside a string from a bracket that opens or closes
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

// entrySession returns the session that the entry names, and an empty id when it names none: an entry that is not a JSON object, has no
// session member or holds one that is not text. The store reads the member the way idx_routing_session reads it, so the check of a save
// and the delete of a session agree on the session an entry names. The entry must be JSON
func entrySession(ctx context.Context, q querier, entry string) (string, error) {
	var named sql.NullString
	err := q.QueryRowContext(ctx, `SELECT CASE WHEN json_type(?1, '$.`+sessions.RouteSessionField+`') = 'text' THEN json_extract(?1, '$.`+
		sessions.RouteSessionField+`') END`, entry).Scan(&named)
	return named.String, err
}

// entryRetired reports whether a route save skips the entry, because the session it names carries a live retirement marker. An entry
// that is not JSON is refused as invalid_params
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

// dropRoutes deletes every routing row, in any scope, whose entry names one of the sessions, inside the caller's write, and returns how
// many it deleted. The delete of a session runs it in the transaction that writes the retirement marker, so no route to a removed
// session outlives the delete, and the sweep of routes runs it in its own write. It matches each row's entry as stored when it runs, so
// a route that a save pointed at another session stays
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

// routesNaming counts the routing rows, in any scope, whose entry names one of the sessions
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

// routeFor returns the entry, in any scope, that names the session and is a JSON object, the one written last first, and nil when no
// entry names it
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

// The chat peer SQL below reads the sessions of chat apps. A session's chat app is its surface, the surface that holds it now and else
// the one that made it. A session is keyed when it has a session key. Times outside the window that routeTimes allows are no times: a
// text, or a number salvaged from a damaged page, never decides how recent a session is

const (
	// routeTimes holds for a stored time the recency of a session trusts: seconds from 0 to 4.2e9
	routeTimes = `BETWEEN 0.0 AND 4200000000.0`
	// resetEnds lists, as SQL text, the end reasons of a chat that started over: a reset, a switch, an idle or daily restart, a
	// suspension and an expired wait to continue. A session of the same peer that ended so after a candidate's last activity fences
	// the candidate
	resetEnds = `'` + sessions.EndReset + `', '` + sessions.EndSwitch + `', '` + sessions.EndIdle + `', '` + sessions.EndDaily + `', '` +
		sessions.EndSuspended + `', '` + sessions.EndResumeExpired + `'`
	// handoffOwned holds for a session that a completed handoff moved to a chat app: it stays the chat's session whatever end the
	// interface it left stamped on it afterwards
	handoffOwned = `s.handoff_state = '` + string(authority.HandoffCompleted) + `'`
	// hasMessages holds for a session s that holds messages: a message count above zero or a stored message
	hasMessages = `(s.message_count > 0 OR EXISTS (SELECT 1 FROM messages WHERE messages.session_id = s.id))`
)

// surfaceOf returns the SQL of the chat app of the session row under the alias: its surface, and the source that made it when no surface
// took it up
func surfaceOf(alias string) string {
	return `COALESCE(NULLIF(` + alias + `.surface, ''), ` + alias + `.source)`
}

// inWindow returns the SQL of the expression when it is a time that routeTimes trusts, and NULL otherwise
func inWindow(expr string) string {
	return `(SELECT win.v FROM (SELECT ` + expr + ` AS v) win WHERE win.v ` + routeTimes + `)`
}

// freshest returns the SQL of the most recent trusted time of a session: the newer of the activity and the newest message time of the
// session id, else the start, and NULL when none of them is a trusted time. The last activity stamp is written at most once a minute, so
// a newer message decides over it. The index of a session's messages by time is named, so the newest trusted time is one range of that
// index whatever statistics the planner holds, and the read never visits every message of the session
func freshest(activity, id, started string) string {
	newest := `(SELECT MAX(act_m.timestamp) FROM messages act_m INDEXED BY idx_messages_session_time WHERE act_m.session_id = ` + id +
		` AND act_m.timestamp ` + routeTimes + `)`
	return `COALESCE((SELECT MAX(act_v.v) FROM (SELECT ` + activity + ` AS v UNION ALL SELECT ` + newest + `) act_v WHERE act_v.v ` +
		routeTimes + `), ` + inWindow(started) + `)`
}

// lastActive returns the SQL of the most recent trusted time of the session row under the alias
func lastActive(alias string) string {
	return freshest(alias+`.last_activity_at`, alias+`.id`, alias+`.started_at`)
}

// resetMarked returns the SQL that holds for a session row under the alias that carries resetMarker: the session a local reset made, which
// starts the conversation over, and every continuation of it, which takes the marker of its parent
func resetMarked(alias string) string {
	return `(CASE WHEN json_valid(` + alias + `.model_config) THEN json_extract(` + alias + `.model_config, '$.` + resetMarker +
		`') END IS NOT NULL)`
}

// chatAdopted returns the SQL that holds for a session row under the alias that a person switched a chat onto
func chatAdopted(alias string) string {
	return `(CASE WHEN json_valid(` + alias + `.model_config) THEN json_extract(` + alias + `.model_config, '$.` + sessions.ChatAdoptedKey +
		`') END IS NOT NULL)`
}

// delegateChild returns the SQL that holds for a session row under the alias that an agent started for a task, by its relation or by the
// subagent source it was made with, unless the chat owns it: a local reset started the conversation over in it or in the session it
// continues, or a person switched the chat onto it. A branch a person made is no such session, and owns its route
func delegateChild(alias string) string {
	return `((` + alias + `.relation = '` + sessions.RelationSubagent + `' OR ` + alias + `.source = '` + sessions.SourceSubagent + `')
		AND NOT ` + resetMarked(alias) + ` AND NOT ` + chatAdopted(alias) + `)`
}

// compressionAncestry makes the recursive table compression_lineage of the session id it binds and every compression ancestor of it, for
// a statement that follows it: each step goes from a continuation to the parent that compression ended, the rule of continuationEdges, so
// a branch, a subagent session or a chat that started over stops it. It reads at most sessions.ChainLimit sessions, so a damaged chain
// that loops ends
var compressionAncestry = `WITH RECURSIVE compression_lineage(id) AS (
	SELECT ?
	UNION
	SELECT parent.id FROM compression_lineage lineage JOIN sessions child ON child.id = lineage.id
		JOIN sessions parent ON parent.id = child.parent_session_id
		WHERE parent.end_reason = '` + sessions.EndCompression + `' AND child.relation = '` + sessions.RelationContinuation + `'
	LIMIT ` + strconv.Itoa(sessions.ChainLimit) + `
)`

// peerHead selects a session row s in the columns scan reads, then whether it holds messages, for the peer queries below
const peerHead = `SELECT ` + columns + `, ` + hasMessages + ` FROM sessions s WHERE `

// peerOpen holds for a session s that its chat can take up again, and peerFence for one that no session of its chat key ended at a
// reset after its last activity
const (
	peerOpen  = `(s.ended_at IS NULL OR ` + handoffOwned + `)`
	peerFence = `NOT EXISTS (SELECT 1 FROM sessions b WHERE b.profile = s.profile AND b.session_key = s.session_key
		AND ` + `COALESCE(NULLIF(b.surface, ''), b.source) = COALESCE(NULLIF(s.surface, ''), s.source) AND b.ended_at IS NOT NULL
		AND b.end_reason IN (` + resetEnds + `) AND b.ended_at > COALESCE(s.last_activity_at, s.started_at))`
)

// peerByKey reads the latest session that a chat key can take up again in a profile, sessions with messages first and then the most
// recent. It binds the profile, the session key and the chat app, and its row scans as scan reads a session with one more bool
var peerByKey = peerHead + `s.profile = ?1 AND s.session_key = ?2 AND ` + surfaceOf("s") + ` = ?3 AND NOT ` + delegateChild("s") + `
	AND ` + peerOpen + ` AND ` + peerFence + `
	ORDER BY ` + hasMessages + ` DESC, COALESCE(s.last_activity_at, s.started_at) DESC, s.started_at DESC, s.id DESC LIMIT 1`

// peerByTuple reads the latest session with messages that a chat peer can take up again in a profile when no session carries its chat
// key, matching user, chat, chat kind and thread as text, the most recent first. It binds the profile, the chat app, the user, the chat,
// the chat kind and the thread, and its row scans as scan reads a session with one more bool
var peerByTuple = peerHead + `s.profile = ?1 AND ` + surfaceOf("s") + ` = ?2 AND COALESCE(s.user_id, '') = ?3
	AND COALESCE(s.chat_id, '') = ?4 AND COALESCE(s.chat_type, '') = ?5 AND COALESCE(s.thread_id, '') = ?6 AND NOT ` + delegateChild("s") + `
	AND ` + peerOpen + ` AND ` + hasMessages + `
	AND NOT EXISTS (SELECT 1 FROM sessions b WHERE b.profile = s.profile AND ` + surfaceOf("b") + ` = ` + surfaceOf("s") + `
		AND COALESCE(b.user_id, '') = COALESCE(s.user_id, '') AND COALESCE(b.chat_id, '') = COALESCE(s.chat_id, '')
		AND COALESCE(b.chat_type, '') = COALESCE(s.chat_type, '') AND COALESCE(b.thread_id, '') = COALESCE(s.thread_id, '')
		AND b.ended_at IS NOT NULL AND b.end_reason IN (` + resetEnds + `) AND b.ended_at > COALESCE(s.last_activity_at, s.started_at))
	ORDER BY COALESCE(s.last_activity_at, s.started_at) DESC, s.started_at DESC, s.id DESC LIMIT 1`

// orphansSQL reads the sessions of a profile, or of every profile for an empty one, that hold messages and have no session key and are
// no branch, subagent session, fork or spawned task, nor a compression continuation of a subagent session, a fork or a spawned task,
// whose conversation starts at that session, oldest started first. A session that a local reset made from a subagent session, and its
// continuations, carry resetMarker and are the conversation the reset started over, so they count. It binds the profile and reads the id,
// the chat app, the user, the start, the parent, the profile, the most recent trusted time and the count of stored messages
var orphansSQL = `SELECT o.id, ` + surfaceOf("o") + `, COALESCE(o.user_id, ''), o.started_at, COALESCE(o.parent_session_id, ''), o.profile,
	` + lastActive("o") + `, (SELECT COUNT(*) FROM messages m WHERE m.session_id = o.id)
	FROM sessions o WHERE (?1 = '' OR o.profile = ?1) AND COALESCE(o.session_key, '') = ''
	AND EXISTS (SELECT 1 FROM messages m WHERE m.session_id = o.id)
	AND o.relation NOT IN ('` + sessions.RelationBranch + `', '` + sessions.RelationSubagent + `', '` + sessions.RelationFork + `', '` +
	sessions.RelationSpawned + `') AND (o.source <> '` + sessions.SourceSubagent + `' OR ` + resetMarked("o") + `)
	AND NOT EXISTS (SELECT 1 FROM sessions r WHERE r.id = o.conversation_id AND r.relation IN ('` + sessions.RelationSubagent + `', '` +
	sessions.RelationFork + `', '` + sessions.RelationSpawned + `'))
	ORDER BY o.started_at, o.id`

// donorColumns are the columns of a donor row d that adoption reads: the id, the session key, the chat, the chat kind, the thread, the
// user, the origin, the display name and the end reason, each empty when it is not stored
const donorColumns = `d.id, d.session_key, COALESCE(d.chat_id, ''), COALESCE(d.chat_type, ''), COALESCE(d.thread_id, ''),
	COALESCE(d.user_id, ''), COALESCE(d.origin_json, ''), COALESCE(d.display_name, ''), COALESCE(d.end_reason, '')`

// lineageDonor reads the parent of an orphan when it is keyed, of the orphan's chat app and of the orphan's profile. It binds the parent,
// the chat app and the profile, and reads donorColumns
const lineageDonor = `SELECT ` + donorColumns + ` FROM sessions d WHERE d.id = ?1 AND COALESCE(d.session_key, '') <> ''
	AND COALESCE(NULLIF(d.surface, ''), d.source) = ?2 AND d.profile = ?3`

// contiguityDonors reads at most two keyed sessions other than the orphan, of its chat app and its profile, whose user is compatible with
// the orphan's, either empty or equal, and whose most recent trusted time lies within the window and before the orphan's, the most recent
// first. It binds the orphan, the chat app, the orphan's user, the start and the end of the window, the orphan's most recent time and the
// profile, and reads donorColumns and the donor's most recent time
var contiguityDonors = `SELECT ` + donorColumns + `, ` + lastActive("d") + ` AS active FROM sessions d
	WHERE COALESCE(d.session_key, '') <> '' AND d.id <> ?1 AND ` + surfaceOf("d") + ` = ?2
	AND (COALESCE(d.user_id, '') = '' OR ?3 = '' OR d.user_id = ?3)
	AND ` + lastActive("d") + ` BETWEEN ?4 AND ?5 AND ` + lastActive("d") + ` < ?6 AND d.profile = ?7
	ORDER BY active DESC, d.id DESC LIMIT 2`
