package sessions

import (
	"maps"
	"slices"
	"testing"
)

// The routing table keeps the routing contract: an entry that is not JSON fails its write and leaves every route unchanged, any JSON
// text is kept unchanged, also a text that points at no session, and the routes for one session are found through their own index
func TestRoutesTakeJSONEntriesOnly(t *testing.T) {
	t.Parallel()
	db := ledgerDB(t)
	route := `INSERT INTO gateway_routing (scope, session_key, entry_json, updated_at) VALUES (?, ?, ?, 1)`
	ledgerRun(t, db, route, "r", "keep", `{"session_id":"s1"}`)
	ledgerRefuses(t, db, "malformed JSON", route, "", "k", "not json")
	ledgerRefuses(t, db, "malformed JSON", route, "r", "x", "x{")
	ledgerRefuses(t, db, "malformed JSON", `UPDATE gateway_routing SET entry_json = 'off' WHERE session_key = 'keep'`)
	odd := `{"session_id":"s1",  "z": 1, "a": [1,2]}`
	ledgerRun(t, db, route, "", "k1", odd)
	ledgerRun(t, db, route, "", "k3", "[1,2]")
	ledgerRun(t, db, route, "", "k4", `{"a": 1}`)
	ledgerRun(t, db, route, "", "k5", `"voice"`)
	rows, err := db.QueryContext(t.Context(), `SELECT session_key, entry_json FROM gateway_routing`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var key, entry string
		if err := rows.Scan(&key, &entry); err != nil {
			t.Fatal(err)
		}
		got[key] = entry
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"keep": `{"session_id":"s1"}`, "k1": odd, "k3": "[1,2]", "k4": `{"a": 1}`, "k5": `"voice"`}
	if !maps.Equal(got, want) {
		t.Fatalf("the routes read %v, want %v", got, want)
	}
	named := `SELECT session_key FROM gateway_routing WHERE json_extract(entry_json, '$.session_id') = 's1' ORDER BY session_key`
	if keys := firstOf(t, db, named); !slices.Equal(keys, []string{"k1", "keep"}) {
		t.Fatalf("the routes of s1 are %v", keys)
	}
	ledgerPlan(t, db, "idx_routing_session", named)
}

// A final reply owed to a chat takes only the delivery states and belongs to the default profile unless the row gives another, and the
// replies still owed are found by state and chat app through their own index
func TestObligationsTakeOnlyTheirStates(t *testing.T) {
	t.Parallel()
	db := ledgerDB(t)
	owe := `INSERT INTO delivery_obligations (obligation_id, session_key, platform, chat_id, content, state, created_at, updated_at)
		VALUES (?, 'k', 'app', 'c', 'hi', ?, 1, 1)`
	for _, state := range []string{"pending", "attempting", "delivered", "failed", "abandoned"} {
		ledgerRun(t, db, owe, "o-"+state, state)
	}
	ledgerRefuses(t, db, "CHECK constraint failed", owe, "o-x", "sent")
	if fallback := ledgerCount(t, db, `SELECT COUNT(*) FROM delivery_obligations WHERE profile = 'default'`); fallback != 5 {
		t.Fatalf("%d replies belong to the default profile", fallback)
	}
	ledgerPlan(t, db, "idx_obligations_state", `SELECT obligation_id FROM delivery_obligations WHERE state = 'pending' AND platform = 'app'`)
}

// A chat that runs one topic for each session keeps one row per chat, a topic is bound to one session and a session to one topic, and a
// deleted session takes its topic with it
func TestTopicsFollowTheirSession(t *testing.T) {
	t.Parallel()
	db := ledgerDB(t)
	ledgerSession(t, db, "s1")
	ledgerSession(t, db, "s2")
	mode := `INSERT INTO telegram_topic_modes (profile, chat_id, user_id, activated_at, updated_at) VALUES ('default', 'c', 'u', 1, 1)`
	ledgerRun(t, db, mode)
	ledgerRefuses(t, db, "UNIQUE constraint failed", mode)
	bind := `INSERT INTO telegram_topic_bindings (profile, chat_id, thread_id, user_id, session_key, session_id, linked_at, updated_at)
		VALUES ('default', 'c', ?, 'u', 'k', ?, 1, 1)`
	ledgerRun(t, db, bind, "t1", "s1")
	ledgerRefuses(t, db, "UNIQUE constraint failed", bind, "t2", "s1")
	ledgerRefuses(t, db, "UNIQUE constraint failed", bind, "t1", "s2")
	ledgerRefuses(t, db, "FOREIGN KEY constraint failed", bind, "t3", "gone")
	ledgerRun(t, db, bind, "t2", "s2")
	ledgerPlan(t, db, "idx_topic_bindings_user", `SELECT thread_id FROM telegram_topic_bindings WHERE profile = 'default' AND user_id = 'u'`)
	ledgerRun(t, db, `DELETE FROM sessions WHERE id = 's1'`)
	if threads := firstOf(t, db, `SELECT thread_id FROM telegram_topic_bindings ORDER BY thread_id`); !slices.Equal(threads, []string{"t2"}) {
		t.Fatalf("the topics left are %v", threads)
	}
}

// firstOf returns the first column from every row that the query returns
func firstOf(t *testing.T, q querier, query string) []string {
	t.Helper()
	rows, err := q.QueryContext(t.Context(), query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	out, err := collect(rows)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return out
}
