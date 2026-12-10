package sessions

import (
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// chatRow adds a session row of the chat app chatapp in the default profile, started at 100, with the columns given by name over those
func chatRow(t *testing.T, db *sql.DB, id string, columns map[string]any) {
	t.Helper()
	names := []string{"id", "profile", "source", "started_at"}
	values := []any{id, "default", "chatapp", 100.0}
	for _, name := range slices.Sorted(maps.Keys(columns)) {
		if i := slices.Index(names, name); i >= 0 {
			values[i] = columns[name]
			continue
		}
		names, values = append(names, name), append(values, columns[name])
	}
	ledgerRun(t, db, `INSERT INTO sessions (`+strings.Join(names, ", ")+`) VALUES (`+marks(len(names))+`)`, values...)
}

// chatMessage stores a message of the session at the time
func chatMessage(t *testing.T, db *sql.DB, session string, at any) {
	t.Helper()
	ledgerRun(t, db, `INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES (?, 'user', 'hi', ?, lower(hex(randomblob(8))))`,
		session, at)
}

// routeRow stores a routing row in the scope
func routeRow(t *testing.T, db *sql.DB, scope, key, entry string) {
	t.Helper()
	ledgerRun(t, db, `INSERT INTO gateway_routing (scope, session_key, entry_json, updated_at) VALUES (?, ?, ?, 1)`, scope, key, entry)
}

// The drop of a deleted session's routes takes every route in any scope whose entry names one of the ids as text, and nothing else: an
// entry naming another session, a number, a list or no session stays. The count of routes naming the ids agrees, and both reads find
// the routes through idx_routing_session, so their cost never grows with the index
func TestDropRoutesTakesTheRoutesNamingTheIDs(t *testing.T) {
	t.Parallel()
	db := ledgerDB(t)
	ctx := t.Context()
	routeRow(t, db, "", "k1", `{"session_id":"s1"}`)
	routeRow(t, db, "said", "k1", `{"session_id":"s1","note":"x"}`)
	routeRow(t, db, "", "k2", `{"session_id":"s2"}`)
	routeRow(t, db, "", "k3", `{"session_id":5}`)
	routeRow(t, db, "", "k4", `[1,2]`)
	routeRow(t, db, "", "k5", `{"mode":"off"}`)
	if n, err := routesNaming(ctx, db, []string{"s1", "5", "gone"}); err != nil || n != 2 {
		t.Fatalf("routesNaming counted %d, %v, want 2", n, err)
	}
	if n, err := routesNaming(ctx, db, nil); err != nil || n != 0 {
		t.Fatalf("routesNaming of no id counted %d, %v", n, err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	dropped, err := dropRoutes(ctx, tx, []string{"s1", "5", "gone"})
	if err != nil || dropped != 2 {
		tx.Rollback()
		t.Fatalf("dropRoutes dropped %d, %v, want 2", dropped, err)
	}
	if none, err := dropRoutes(ctx, tx, nil); err != nil || none != 0 {
		tx.Rollback()
		t.Fatalf("dropRoutes of no id dropped %d, %v", none, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if keys := firstOf(t, db, `SELECT scope || '/' || session_key FROM gateway_routing ORDER BY scope, session_key`); !slices.Equal(keys,
		[]string{"/k2", "/k3", "/k4", "/k5"}) {
		t.Fatalf("the routes left are %v", keys)
	}
	ledgerPlan(t, db, "idx_routing_session", namedDelete, `["s1","5","gone"]`)
	ledgerPlan(t, db, "idx_routing_session", namedCount, `["s1","5","gone"]`)
}

// A route is retired while the session it names carries a live marker: a user's delete for good, a sweep's until the retry horizon. An
// entry that names no session as text is never retired, and an entry that is not JSON in UTF-8 is refused as invalid_params. The batch
// statement of a whole-scope save judges every entry of a batch as the single check does
func TestRetiredRoutesFollowTheLiveMarker(t *testing.T) {
	t.Parallel()
	db := ledgerDB(t)
	ctx := t.Context()
	marker := `INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES (?, ?, ?)`
	ledgerRun(t, db, marker, "deleted", beyondHorizon(), 0)
	ledgerRun(t, db, marker, "swept", now(), 1)
	ledgerRun(t, db, marker, "aged", beyondHorizon(), 1)
	ledgerRun(t, db, marker, "5", now(), 0)
	cases := map[string]bool{
		`{"session_id":"deleted"}`:          true,
		`{"session_id":"swept","x":[1]}`:    true,
		`{"session_id":"aged"}`:             false,
		`{"session_id":"live"}`:             false,
		`{"session_id":5}`:                  false,
		`{"session_id":{"id":"deleted"}}`:   false,
		`[1,2]`:                             false,
		`"deleted"`:                         false,
		`{"a":1}`:                           false,
		`{"session_id":"deleted","y":null}`: true,
	}
	entries := map[string]string{}
	for entry, want := range cases {
		if got, err := entryRetired(ctx, db, entry); err != nil || got != want {
			t.Fatalf("entryRetired(%s) = %v, %v, want %v", entry, got, err, want)
		}
		entries["key "+entry] = entry
	}
	keys := slices.Sorted(maps.Keys(entries))
	batches, err := routeBatches(keys, entries, 3)
	if err != nil || len(batches) != 4 {
		t.Fatalf("routeBatches made %d batches, %v, want 4", len(batches), err)
	}
	var retired []string
	for _, batch := range batches {
		var found string
		if err := db.QueryRowContext(ctx, batchRetired, batch, fenceHorizon()).Scan(&found); err != nil {
			t.Fatal(err)
		}
		var batchKeys []string
		if err := json.Unmarshal([]byte(found), &batchKeys); err != nil {
			t.Fatal(err)
		}
		retired = append(retired, batchKeys...)
	}
	var want []string
	for _, key := range keys {
		if cases[entries[key]] {
			want = append(want, key)
		}
	}
	if slices.Sort(retired); !slices.Equal(retired, want) {
		t.Fatalf("the batches retired %v, want %v", retired, want)
	}
	// An entry nested deeper than the JSON functions of the store read is refused the same way, and one at that depth is read. A bracket
	// inside a string never counts
	deep := strings.Repeat("[", routeDepth+1) + strings.Repeat("]", routeDepth+1)
	for _, bad := range []string{"not json", "x{", "", "{\"session_id\":\"\xff\"}", deep} {
		if _, err := entryRetired(ctx, db, bad); !isInvalidEntry(err) {
			t.Fatalf("entryRetired(%.40q) answered %v", bad, err)
		}
	}
	for entry, nesting := range map[string]int{`"[[{"`: 0, `[]`: 1, `{"a":[{"b":"]}\"["}]}`: 3, deep[1 : len(deep)-1]: routeDepth} {
		if got := entryNesting(entry); got != nesting {
			t.Fatalf("entryNesting(%.40q) = %d, want %d", entry, got, nesting)
		}
	}
	if retired, err := entryRetired(ctx, db, deep[1:len(deep)-1]); err != nil || retired {
		t.Fatalf("an entry at the deepest nesting answered %v, %v", retired, err)
	}
}

// isInvalidEntry reports whether the error is the invalid_params refusal of a routing entry that is not JSON
func isInvalidEntry(err error) bool {
	refusal, ok := fault.Refused(err)
	return ok && refusal.Reason == fault.ReasonInvalidParams && refusal.Field == "entry_json"
}

// The recency of a session is the newer of its last activity and its newest message, else its start, and a time outside the trusted
// window never decides it: a salvaged number past the window is passed over and a session with no trusted time reads none
func TestRecencyTrustsOnlyItsWindow(t *testing.T) {
	t.Parallel()
	db := ledgerDB(t)
	chatRow(t, db, "garbage", map[string]any{"last_activity_at": 5e246})
	chatMessage(t, db, "garbage", 300.0)
	chatRow(t, db, "active", map[string]any{"last_activity_at": 500.0})
	chatMessage(t, db, "active", 300.0)
	chatRow(t, db, "newer", map[string]any{"last_activity_at": 200.0})
	chatMessage(t, db, "newer", 400.0)
	chatRow(t, db, "started", nil)
	chatRow(t, db, "none", map[string]any{"started_at": -5.0, "last_activity_at": 9e99})
	want := map[string]sql.NullFloat64{"garbage": {Float64: 300, Valid: true}, "active": {Float64: 500, Valid: true},
		"newer": {Float64: 400, Valid: true}, "started": {Float64: 100, Valid: true}, "none": {}}
	for id, recency := range want {
		var got sql.NullFloat64
		if err := db.QueryRowContext(t.Context(), `SELECT `+lastActive("s")+` FROM sessions s WHERE s.id = ?`, id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != recency {
			t.Fatalf("the recency of %s is %v, want %v", id, got, recency)
		}
	}
}

// The compression lineage of a session holds it and each parent that compression ended above a continuation, and stops at a branch, a
// subagent session and a chat that started over. A damaged chain that loops ends
func TestCompressionLineageClimbsContinuationsOnly(t *testing.T) {
	t.Parallel()
	db := ledgerDB(t)
	chatRow(t, db, "root", map[string]any{"end_reason": "compression", "ended_at": 110.0})
	chatRow(t, db, "c1", map[string]any{"parent_session_id": "root", "relation": "continuation", "end_reason": "compression", "ended_at": 120.0})
	chatRow(t, db, "c2", map[string]any{"parent_session_id": "c1", "relation": "continuation"})
	chatRow(t, db, "branch", map[string]any{"parent_session_id": "c1", "relation": "branch"})
	chatRow(t, db, "sub", map[string]any{"parent_session_id": "root", "relation": "subagent"})
	// A local reset of a session that compression ended starts a conversation of its own, so its lineage holds it alone
	chatRow(t, db, "reset", map[string]any{"parent_session_id": "c1", "model_config": `{"_reset_from":"c1"}`, "started_at": 115.0})
	chatRow(t, db, "x", map[string]any{"relation": "continuation", "end_reason": "compression"})
	chatRow(t, db, "y", map[string]any{"parent_session_id": "x", "relation": "continuation", "end_reason": "compression"})
	ledgerRun(t, db, `UPDATE sessions SET parent_session_id = 'y' WHERE id = 'x'`)
	for from, want := range map[string][]string{"c2": {"c1", "c2", "root"}, "branch": {"branch"}, "sub": {"sub"}, "reset": {"reset"},
		"x": {"x", "y"}} {
		rows, err := db.QueryContext(t.Context(), compressionAncestry+` SELECT id FROM compression_lineage ORDER BY id`, from)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := collect(rows); err != nil || !slices.Equal(got, want) {
			t.Fatalf("the lineage of %s is %v, %v, want %v", from, got, err, want)
		}
	}
}

// peerRead returns the id of the session the peer query picks and whether it holds messages, an empty id when it picks none
func peerRead(t *testing.T, db *sql.DB, query string, args ...any) (string, bool) {
	t.Helper()
	var messages bool
	session, err := scan(db.QueryRowContext(t.Context(), query, args...), &messages)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false
	}
	if err != nil {
		t.Fatalf("the peer query failed: %v", err)
	}
	return session.GetId(), messages
}

// The chat key of a profile takes up its latest open session, sessions with messages first. A subagent session is left out unless a
// person switched the chat onto it, a session of another profile is never taken, and a session of the key that ended at a reset after a
// candidate's last activity fences the candidate. The chat peer, matched as text, takes up only a session with messages
func TestPeerQueriesTakeUpTheChatSession(t *testing.T) {
	t.Parallel()
	db := ledgerDB(t)
	key := "agent:main:chatapp:dm:1"
	byKey := func() (string, bool) { return peerRead(t, db, peerByKey, "default", key, "chatapp") }
	chatRow(t, db, "old", map[string]any{"session_key": key, "last_activity_at": 150.0, "message_count": 2})
	chatRow(t, db, "fresh", map[string]any{"session_key": key, "started_at": 200.0, "last_activity_at": 250.0})
	chatRow(t, db, "sub", map[string]any{"session_key": key, "parent_session_id": "old", "relation": "subagent", "started_at": 300.0,
		"message_count": 5})
	chatRow(t, db, "made", map[string]any{"session_key": key, "source": "subagent", "surface": "chatapp", "started_at": 310.0, "message_count": 5})
	chatRow(t, db, "elsewhere", map[string]any{"profile": "work", "session_key": key, "started_at": 400.0, "message_count": 9})
	if id, messages := byKey(); id != "old" || !messages {
		t.Fatalf("the chat key took up %q, %v, want old with messages", id, messages)
	}
	chatRow(t, db, "adopted", map[string]any{"session_key": key, "relation": "subagent", "model_config": `{"_chat_adopted":true}`,
		"started_at": 500.0, "last_activity_at": 500.0, "message_count": 1})
	if id, _ := byKey(); id != "adopted" {
		t.Fatalf("the chat key took up %q, want the session the chat was switched onto", id)
	}
	chatRow(t, db, "reset", map[string]any{"session_key": key, "started_at": 550.0, "ended_at": 600.0, "end_reason": "session_reset",
		"message_count": 3})
	if id, _ := byKey(); id != "" {
		t.Fatalf("the reset left %q to take up", id)
	}
	chatRow(t, db, "after", map[string]any{"session_key": key, "started_at": 700.0})
	if id, messages := byKey(); id != "after" || messages {
		t.Fatalf("the chat key took up %q, %v, want after without messages", id, messages)
	}
	chatRow(t, db, "handed", map[string]any{"session_key": key, "started_at": 800.0, "ended_at": 810.0, "end_reason": "imported",
		"handoff_state": "completed"})
	if id, _ := byKey(); id != "handed" {
		t.Fatalf("the chat key took up %q, want the session a handoff moved here", id)
	}
	// A session that ended for any other reason is not taken, nor the continuation of a subagent session. The continuation of a session
	// that a local reset made from a subagent session carries the reset marker, so the chat owns it and takes it up
	chatRow(t, db, "compressed", map[string]any{"session_key": key, "started_at": 900.0, "ended_at": 905.0, "end_reason": "compression",
		"message_count": 3})
	chatRow(t, db, "sub-c1", map[string]any{"session_key": key, "source": "subagent", "surface": "chatapp", "relation": "continuation",
		"parent_session_id": "sub", "model_config": `{"_delegate_from":"old"}`, "started_at": 910.0, "message_count": 4})
	if id, _ := byKey(); id != "handed" {
		t.Fatalf("the chat key took up %q, want the session a handoff moved here", id)
	}
	chatRow(t, db, "reset-c1", map[string]any{"session_key": key, "source": "subagent", "surface": "chatapp", "relation": "continuation",
		"model_config": `{"_reset_from":"sub"}`, "started_at": 920.0, "message_count": 2})
	if id, messages := byKey(); id != "reset-c1" || !messages {
		t.Fatalf("the chat key took up %q, %v, want the continuation of the reset", id, messages)
	}
	byTuple := func(thread string) (string, bool) {
		return peerRead(t, db, peerByTuple, "default", "chatapp", "u", "c", "dm", thread)
	}
	chatRow(t, db, "t1", map[string]any{"user_id": "u", "chat_id": "c", "chat_type": "dm", "message_count": 1})
	chatRow(t, db, "t2", map[string]any{"user_id": "u", "chat_id": "c", "chat_type": "dm", "started_at": 200.0})
	chatRow(t, db, "t3", map[string]any{"source": "app", "surface": "chatapp", "user_id": "u", "chat_id": "c", "chat_type": "dm",
		"thread_id": "x", "started_at": 300.0})
	chatMessage(t, db, "t3", 300.0)
	if id, messages := byTuple(""); id != "t1" || !messages {
		t.Fatalf("the peer took up %q, %v, want t1", id, messages)
	}
	if id, _ := byTuple("x"); id != "t3" {
		t.Fatalf("the peer in the thread took up %q, want t3", id)
	}
	// The peer of another profile is never taken and its reset fences nothing here. A reset of the peer after the last activity of a
	// candidate fences it, in its own thread only, and a hidden and archived session is taken like any other
	tuple := map[string]any{"user_id": "u", "chat_id": "c", "chat_type": "dm"}
	with := func(columns map[string]any) map[string]any {
		merged := maps.Clone(tuple)
		maps.Copy(merged, columns)
		return merged
	}
	chatRow(t, db, "t-elsewhere", with(map[string]any{"profile": "work", "started_at": 400.0, "message_count": 9}))
	chatRow(t, db, "t-reset-work", with(map[string]any{"profile": "work", "started_at": 120.0, "ended_at": 500.0,
		"end_reason": "session_reset"}))
	if id, _ := byTuple(""); id != "t1" {
		t.Fatalf("the peer took up %q, want t1 of its own profile", id)
	}
	chatRow(t, db, "t-reset", with(map[string]any{"started_at": 150.0, "ended_at": 160.0, "end_reason": "idle", "message_count": 1}))
	if id, _ := byTuple(""); id != "" {
		t.Fatalf("the reset of the peer left %q to take up", id)
	}
	if id, _ := byTuple("x"); id != "t3" {
		t.Fatalf("the reset of the peer fenced the thread too: %q", id)
	}
	chatRow(t, db, "t-hidden", with(map[string]any{"started_at": 300.0, "message_count": 1, "hidden": 1, "archived": 1}))
	if id, _ := byTuple(""); id != "t-hidden" {
		t.Fatalf("the peer took up %q, want the hidden and archived session", id)
	}
}

// donorRead returns the ids the donor query reads, in its order
func donorRead(t *testing.T, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		fields := make([]any, 9)
		var text [9]string
		for i := range fields {
			fields[i] = &text[i]
		}
		if strings.Contains(query, " AS active ") {
			var active sql.NullFloat64
			fields = append(fields, &active)
		}
		if err := rows.Scan(fields...); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, text[0])
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

// An orphan is an unkeyed session with messages that is no branch, subagent session, fork or spawned task. Its parent is its donor when
// the parent is keyed on the same chat app and profile, and otherwise the keyed sessions of a compatible user that fell quiet within the
// window and before the orphan are its candidates, the most recent first and at most two
func TestOrphanQueriesNameTheirDonors(t *testing.T) {
	t.Parallel()
	db := ledgerDB(t)
	chatRow(t, db, "donor", map[string]any{"session_key": "k", "user_id": "u", "started_at": 900.0, "last_activity_at": 1000.0})
	chatRow(t, db, "orphan", map[string]any{"user_id": "u", "started_at": 1100.0})
	chatMessage(t, db, "orphan", 1200.0)
	chatRow(t, db, "child", map[string]any{"parent_session_id": "donor", "relation": "continuation", "started_at": 1300.0})
	chatMessage(t, db, "child", 1300.0)
	for i, relation := range []string{"branch", "subagent", "fork", "spawned"} {
		id := "skip-" + relation
		chatRow(t, db, id, map[string]any{"relation": relation, "started_at": 1400.0 + float64(i)})
		chatMessage(t, db, id, 1400.0)
	}
	chatRow(t, db, "elsewhere", map[string]any{"profile": "work", "started_at": 1500.0})
	chatMessage(t, db, "elsewhere", 1500.0)
	orphans := func(profile string) []string {
		rows, err := db.QueryContext(t.Context(), orphansSQL, profile)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id, surface, user, parent, owner string
			var started float64
			var active sql.NullFloat64
			var messages int
			if err := rows.Scan(&id, &surface, &user, &started, &parent, &owner, &active, &messages); err != nil {
				t.Fatal(err)
			}
			if surface != "chatapp" || messages != 1 || !active.Valid {
				t.Fatalf("the orphan %s reads surface %q, %d messages and recency %v", id, surface, messages, active)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return ids
	}
	if ids := orphans("default"); !slices.Equal(ids, []string{"orphan", "child"}) {
		t.Fatalf("the orphans of the profile are %v", ids)
	}
	if ids := orphans(""); !slices.Equal(ids, []string{"orphan", "child", "elsewhere"}) {
		t.Fatalf("the orphans of every profile are %v", ids)
	}
	if ids := donorRead(t, db, lineageDonor, "donor", "chatapp", "default"); !slices.Equal(ids, []string{"donor"}) {
		t.Fatalf("the lineage donor is %v", ids)
	}
	if ids := donorRead(t, db, lineageDonor, "donor", "chatapp", "work"); len(ids) != 0 {
		t.Fatalf("a donor of another profile was named: %v", ids)
	}
	window := func() []string {
		return donorRead(t, db, contiguityDonors, "orphan", "chatapp", "u", 200.0, 2000.0, 1200.0, "default")
	}
	if ids := window(); !slices.Equal(ids, []string{"donor"}) {
		t.Fatalf("the contiguity donors are %v", ids)
	}
	chatRow(t, db, "late", map[string]any{"session_key": "k2", "user_id": "u", "last_activity_at": 1250.0})
	chatRow(t, db, "stranger", map[string]any{"session_key": "k3", "user_id": "v", "last_activity_at": 1050.0})
	chatRow(t, db, "anyone", map[string]any{"session_key": "k4", "last_activity_at": 1100.0})
	if ids := window(); !slices.Equal(ids, []string{"anyone", "donor"}) {
		t.Fatalf("the contiguity donors are %v, want the compatible ones before the orphan", ids)
	}
	// A session a local reset made from a subagent session is the conversation the reset started over, and so is its continuation, which
	// carries the marker. The continuation of a subagent session, a fork or a spawned task belongs to the conversation of that session
	chatRow(t, db, "reset-sub", map[string]any{"source": "subagent", "surface": "chatapp", "model_config": `{"_reset_from":"x"}`,
		"conversation_id": "reset-sub", "started_at": 1600.0})
	chatMessage(t, db, "reset-sub", 1600.0)
	chatRow(t, db, "reset-sub-c1", map[string]any{"source": "subagent", "surface": "chatapp", "relation": "continuation",
		"parent_session_id": "reset-sub", "conversation_id": "reset-sub", "model_config": `{"_reset_from":"x"}`, "started_at": 1700.0})
	chatMessage(t, db, "reset-sub-c1", 1700.0)
	for i, root := range []string{"skip-subagent", "skip-fork", "skip-spawned"} {
		id := root + "-c1"
		chatRow(t, db, id, map[string]any{"relation": "continuation", "parent_session_id": root, "conversation_id": root,
			"started_at": 1800.0 + float64(i)})
		chatMessage(t, db, id, 1800.0)
	}
	if ids := orphans("default"); !slices.Equal(ids, []string{"orphan", "child", "reset-sub", "reset-sub-c1"}) {
		t.Fatalf("the orphans of the profile are %v, want the reset conversation too", ids)
	}
}
