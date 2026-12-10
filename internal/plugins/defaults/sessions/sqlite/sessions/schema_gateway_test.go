package sessions

import (
	"maps"
	"slices"
	"testing"
)

// gateway_routing rejects malformed JSON, preserves valid JSON verbatim, and indexes $.session_id via idx_routing_session.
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
		t.Fatalf("routes = %v, want %v", got, want)
	}
	named := `SELECT session_key FROM gateway_routing WHERE json_extract(entry_json, '$.session_id') = 's1' ORDER BY session_key`
	if keys := firstOf(t, db, named); !slices.Equal(keys, []string{"k1", "keep"}) {
		t.Fatalf("routes for s1 = %v", keys)
	}
	ledgerPlan(t, db, "idx_routing_session", named)
}

// delivery_obligations enforces valid states, defaults profile to 'default', and indexes by (state, platform).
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
		t.Fatalf("default profile count = %d, want 5", fallback)
	}
	ledgerPlan(t, db, "idx_obligations_state", `SELECT obligation_id FROM delivery_obligations WHERE state = 'pending' AND platform = 'app'`)
}

// telegram_topic_modes enforces one row per chat, and telegram_topic_bindings enforces unique session bindings and cascades on session delete.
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
		t.Fatalf("remaining topics = %v, want [t2]", threads)
	}
}

// firstOf returns the first column from every row produced by query.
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
