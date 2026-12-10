package sessions

import (
	"strings"
	"testing"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// TestRekeyAndClearCarryTheChatRecords checks that a profile rename moves the chat topics and the final replies owed to the profile's
// chats to the new name with their chat keys, that a topic the new name keeps for the same chat refuses the rename and changes nothing,
// and that a profile delete removes the topics and abandons the replies still undelivered, leaving a delivered one and the replies of a
// profile whose name only starts with the same letters as they were (upstream test_rekey_moves_delivery_obligations_to_the_new_name,
// test_rekey_topic_binding_collision_writes_nothing, test_purge_abandons_unfinished_replies_and_leaves_delivered_history)
func TestRekeyAndClearCarryTheChatRecords(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	made, err := st.Create(ctx, &sessionsv1.Session{Profile: "work", Source: "telegram"})
	if err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `INSERT INTO telegram_topic_modes (profile, chat_id, user_id, activated_at, updated_at) VALUES ('work', '7', 'u', 1, 1)`)
	fencedExec(t, st, `INSERT INTO telegram_topic_bindings (profile, chat_id, thread_id, user_id, session_key, session_id, linked_at,
		updated_at) VALUES ('work', '7', '3', 'u', 'agent:work:telegram:dm:7:3', ?, 1, 1)`, made.GetId())
	fencedExec(t, st, `INSERT INTO delivery_obligations (obligation_id, session_key, platform, chat_id, content, state, created_at,
		updated_at, profile) VALUES ('owed', 'agent:work:telegram:dm:7', 'telegram', '7', 'hi', 'failed', 1, 1, 'work'),
		('sent', 'agent:work:telegram:dm:7', 'telegram', '7', 'hi', 'delivered', 1, 1, 'work'),
		('keyed', 'agent:work:telegram:dm:8', 'telegram', '8', 'hi', 'pending', 1, 1, 'other'),
		('tagged', 'telegram:dm:42', 'telegram', '42', 'hi', 'pending', 1, 1, 'work'),
		('stray', 'agent:work_x:telegram:dm:9', 'telegram', '9', 'hi', 'pending', 1, 1, 'work_x')`)
	if err := st.Rekey(ctx, "work", "home"); err != nil {
		t.Fatal(err)
	}
	for query, want := range map[string]string{
		`SELECT group_concat(profile) FROM telegram_topic_modes`:                          "home",
		`SELECT group_concat(profile || '|' || session_key) FROM telegram_topic_bindings`: "home|agent:home:telegram:dm:7:3",
		`SELECT group_concat(obligation_id || '|' || profile || '|' || session_key, ' ') FROM (SELECT * FROM delivery_obligations
			ORDER BY obligation_id)`: "keyed|other|agent:home:telegram:dm:8 owed|home|agent:home:telegram:dm:7 " +
			"sent|home|agent:home:telegram:dm:7 stray|work_x|agent:work_x:telegram:dm:9 tagged|home|telegram:dm:42",
	} {
		if got := fencedText(t, st, query); got != want {
			t.Fatalf("%s reads %q after the rename, want %q", query, got, want)
		}
	}
	fencedExec(t, st, `INSERT INTO telegram_topic_modes (profile, chat_id, user_id, activated_at, updated_at) VALUES ('play', '7', 'u', 1, 1)`)
	if err := st.Rekey(ctx, "home", "play"); err == nil || !strings.Contains(err.Error(), `keep topics for the chat "7"`) {
		t.Fatalf("a rename onto a profile with a topic of the same chat gave %v", err)
	}
	if got := fencedText(t, st, `SELECT profile FROM sessions WHERE id = ?`, made.GetId()); got != "home" {
		t.Fatalf("the refused rename moved the session to %s", got)
	}
	if got := fencedText(t, st, `SELECT group_concat(profile) FROM delivery_obligations WHERE obligation_id IN ('owed', 'tagged')`); got != "home,home" {
		t.Fatalf("the refused rename moved the owed replies to %s", got)
	}
	if err := st.Clear(ctx, "home"); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{`SELECT COUNT(*) FROM telegram_topic_modes WHERE profile = 'home'`,
		`SELECT COUNT(*) FROM telegram_topic_bindings WHERE profile = 'home'`} {
		if n := readCount(t, st, query); n != 0 {
			t.Fatalf("%s counts %d after the profile delete", query, n)
		}
	}
	// An abandoned reply takes the time of the delete, so the ledger's retention counts from it; the others keep theirs
	if got := fencedText(t, st, `SELECT group_concat(obligation_id || '|' || state || '|' || (updated_at > 1), ' ') FROM (SELECT * FROM
		delivery_obligations ORDER BY obligation_id)`); got != "keyed|abandoned|1 owed|abandoned|1 sent|delivered|0 stray|pending|0 tagged|abandoned|1" {
		t.Fatalf("the replies after the profile delete read %q", got)
	}
}
