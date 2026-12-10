package sessions

import (
	"database/sql"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The unbound sessions of a person on a chat app are theirs in the profile on that app, its surface deciding over the source that made
// it, without those a topic binding or a route of the app names and without those a summary ended, the newest activity first, at most
// the limit, each with its first prompt as the preview
func TestUnboundListsTheSessionsATopicCanTakeUp(t *testing.T) {
	t.Parallel()
	st, topics := topicStore(t)
	ctx := t.Context()
	made := func(id, profile, source, surface, user string, active float64) {
		t.Helper()
		if _, err := st.Create(ctx, &sessionsv1.Session{Id: id, Profile: profile, Source: source, Surface: surface,
			Peer: &sessionsv1.Peer{UserId: user}}, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "first words of " + id}); err != nil {
			t.Fatal(err)
		}
		if err := st.write(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE sessions SET last_activity_at = ?, started_at = ? WHERE id = ?`, active, active-100, id)
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `UPDATE messages SET timestamp = ? WHERE session_id = ?`, active-50, id)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	made("older", "default", "telegram", "", "u", 1_000_000)
	made("newer", "default", "telegram", "", "u", 2_000_000)
	made("resumed", "default", "tui", "telegram", "u", 1_500_000)
	made("bound", "default", "telegram", "", "u", 3_000_000)
	made("routed", "default", "telegram", "", "u", 3_100_000)
	made("summed", "default", "telegram", "", "u", 3_200_000)
	made("theirs", "default", "telegram", "", "someone", 3_300_000)
	made("work", "work", "telegram", "", "u", 3_400_000)
	made("desk", "default", "tui", "", "u", 3_500_000)
	if _, err := topics.BindTopic(ctx, sessions.TopicBind{Chat: "u", Thread: "5", User: "u", Key: "k", Session: "bound"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetRoute(ctx, "telegram", "agent:main:telegram:dm:u", `{"session_id":"routed"}`); err != nil {
		t.Fatal(err)
	}
	// A route of another scope names no chat the app talks in
	if err := st.SetRoute(ctx, "telegram/voice", "agent:main:telegram:u", `{"session_id":"newer"}`); err != nil {
		t.Fatal(err)
	}
	// Only a compression ends a session for compression, so the fixture stores that end as Continue writes it
	fencedExec(t, st, `UPDATE sessions SET ended_at = started_at, end_reason = ? WHERE id = 'summed'`, sessions.EndCompression)
	listed, err := st.Unbound(ctx, "default", "telegram", "u", 10)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, session := range listed {
		ids = append(ids, session.GetId())
		if session.GetPreview() != "first words of "+session.GetId() {
			t.Fatalf("%s previews %q", session.GetId(), session.GetPreview())
		}
	}
	if !slices.Equal(ids, []string{"newer", "resumed", "older"}) {
		t.Fatalf("the unbound sessions are %v", ids)
	}
	if listed, err := st.Unbound(ctx, "default", "telegram", "u", 1); err != nil || len(listed) != 1 || listed[0].GetId() != "newer" {
		t.Fatalf("a limit of one lists %v, %v", listed, err)
	}
	if listed, err := st.Unbound(ctx, "default", "telegram", "u", 0); err != nil || len(listed) != 0 {
		t.Fatalf("a limit of none lists %v, %v", listed, err)
	}
	// A negative limit lists every unbound session, as upstream's LIMIT reads it
	if listed, err := st.Unbound(ctx, "default", "telegram", "u", -1); err != nil || len(listed) != 3 || listed[2].GetId() != "older" {
		t.Fatalf("a negative limit lists %v, %v", listed, err)
	}
	// The binding goes with its session, and a session the route no longer names is free again
	if err := st.SetRoute(ctx, "telegram", "agent:main:telegram:dm:u", `{"session_id":"elsewhere"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := topics.DeleteTopic(ctx, "", "u", "5"); err != nil {
		t.Fatal(err)
	}
	listed, _ = st.Unbound(ctx, "default", "telegram", "u", 2)
	if len(listed) != 2 || listed[0].GetId() != "routed" || listed[1].GetId() != "bound" {
		t.Fatalf("after the route and the binding let go: %v", listed)
	}
	// An app with no topic tables binds nothing, and its own routes still count
	made("chat", "default", "discord", "", "u", 4_000_000)
	if listed, err := st.Unbound(ctx, "default", "discord", "u", 10); err != nil || len(listed) != 1 || listed[0].GetId() != "chat" {
		t.Fatalf("an app with no topic tables lists %v, %v", listed, err)
	}
}

// recencySteps returns the steps of the plan SQLite makes for the query
func recencySteps(t *testing.T, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	var steps []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		steps = append(steps, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return steps
}

// The recency that the unbound list sorts by and that the orphan reads window by takes the newest message time of a session from the
// index of its messages by time, also with statistics ANALYZE gathered while that index had no row in them, so no read visits every
// message of every session it lists (upstream test_session_listings_search_messages_only_through_the_timestamp_index)
func TestRecencyReadsTheTimeIndexOfMessages(t *testing.T) {
	t.Parallel()
	db := ledgerDB(t)
	for i := range 4 {
		id := "s" + strconv.Itoa(i)
		chatRow(t, db, id, map[string]any{"user_id": "u", "source": "telegram"})
		for j := range 40 {
			chatMessage(t, db, id, 1000.0+float64(j))
		}
	}
	ledgerRun(t, db, `ANALYZE`)
	ledgerRun(t, db, `DELETE FROM sqlite_stat1 WHERE idx = 'idx_messages_session_time'`)
	for query, args := range map[string][]any{
		unboundSQL("telegram"): {"default", "telegram", "u", "telegram", 2},
		orphansSQL:             {""},
		contiguityDonors:       {"s0", "telegram", "u", 0.0, 2000.0, 2000.0, "default"},
	} {
		steps := recencySteps(t, db, query, args...)
		recency := 0
		for _, step := range steps {
			if !strings.Contains(step, " act_m ") {
				continue
			}
			recency++
			if !strings.HasPrefix(step, "SEARCH act_m ") || !strings.Contains(step, "INDEX idx_messages_session_time (") {
				t.Fatalf("the newest message time is read by %q in %v", step, steps)
			}
		}
		if recency == 0 {
			t.Fatalf("no step reads the newest message time: %v", steps)
		}
	}
}
