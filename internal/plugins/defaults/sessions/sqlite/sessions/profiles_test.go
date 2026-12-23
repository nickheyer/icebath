package sessions

import (
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Verifies that Rekey moves chat topics and delivery obligations, rejects topic collisions atomically, and Clear abandons undelivered obligations.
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
			t.Fatalf("%s returned %q after rename, want %q", query, got, want)
		}
	}
	fencedExec(t, st, `INSERT INTO telegram_topic_modes (profile, chat_id, user_id, activated_at, updated_at) VALUES ('play', '7', 'u', 1, 1)`)
	if err := st.Rekey(ctx, "home", "play"); err == nil || !strings.Contains(err.Error(), `configure topics for chat "7"`) {
		t.Fatalf("renaming onto colliding topic returned %v", err)
	}
	if got := fencedText(t, st, `SELECT profile FROM sessions WHERE id = ?`, made.GetId()); got != "home" {
		t.Fatalf("refused rename moved session to %s", got)
	}
	if got := fencedText(t, st, `SELECT group_concat(profile) FROM delivery_obligations WHERE obligation_id IN ('owed', 'tagged')`); got != "home,home" {
		t.Fatalf("refused rename moved obligations to %s", got)
	}
	if err := st.Clear(ctx, "home"); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{`SELECT COUNT(*) FROM telegram_topic_modes WHERE profile = 'home'`,
		`SELECT COUNT(*) FROM telegram_topic_bindings WHERE profile = 'home'`} {
		if n := readCount(t, st, query); n != 0 {
			t.Fatalf("%s returned %d after profile clear", query, n)
		}
	}
	// Abandoned obligations update updated_at for retention tracking; others keep their timestamps.
	if got := fencedText(t, st, `SELECT group_concat(obligation_id || '|' || state || '|' || (updated_at > 1), ' ') FROM (SELECT * FROM
		delivery_obligations ORDER BY obligation_id)`); got != "keyed|abandoned|1 owed|abandoned|1 sent|delivered|0 stray|pending|0 tagged|abandoned|1" {
		t.Fatalf("obligations after profile clear = %q", got)
	}
}

func TestMovableMatchesRekeyWithoutMutatingStore(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()

	workSess, err := st.Create(ctx, &sessionsv1.Session{Profile: "work", Source: "cli", Title: "Shared Title"})
	if err != nil {
		t.Fatal(err)
	}
	id := workSess.GetId()
	// Insert an expired compression lock row so we can confirm Movable rolls back even lock cleanup.
	fencedExec(t, st, `INSERT INTO compression_locks (session_id, holder, acquired_at, expires_at) VALUES (?, 'expired-holder', 1, 2)`, id)

	assertUnchanged := func(label string) {
		t.Helper()
		if got := fencedText(t, st, `SELECT profile FROM sessions WHERE id = ?`, id); got != "work" {
			t.Fatalf("%s: session moved to %q, want work", label, got)
		}
		if n := readCount(t, st, `SELECT COUNT(*) FROM compression_locks WHERE session_id = ?`, id); n != 1 {
			t.Fatalf("%s: expired compression lock count = %d, want 1 (rollback left it intact)", label, n)
		}
	}

	// Idle profile passes Movable and leaves everything untouched.
	if err := st.Movable(ctx, "work", "dest"); err != nil {
		t.Fatalf("Movable on idle profile = %v, want nil", err)
	}
	assertUnchanged("idle")

	// Queued admission causes busy refusal naming the session.
	epoch := begunEpoch(t, st, "movable")
	queued, _, err := ledger{st}.Admit(ctx, authority.Input{
		Epoch:     epoch,
		Principal: authority.PrincipalLocal.With("movable"),
		Session:   id,
		Request:   "req-queued",
		Payload:   map[string]any{"text": "pending work"},
	})
	if err != nil {
		t.Fatal(err)
	}
	err = st.Movable(ctx, "work", "dest")
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonSessionBusy || !strings.Contains(refusal.Detail, id) {
		t.Fatalf("Movable with queued admission = %v, want session_busy naming %s", err, id)
	}
	assertUnchanged("queued admission")
	if _, err := (ledger{st}).Cancel(ctx, epoch, queued.ID); err != nil {
		t.Fatal(err)
	}

	// Unknown execution causes unknown_execution refusal.
	ledgerInsert(t, st, "unk-movable", id, "[]", "unknown", "", int64(epoch), 1)
	err = st.Movable(ctx, "work", "dest")
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonUnknownExecution {
		t.Fatalf("Movable with unknown execution = %v, want unknown_execution", err)
	}
	assertUnchanged("unknown execution")
	fencedExec(t, st, `DELETE FROM admissions WHERE admission_id = 'unk-movable'`)

	// Title collision matches Rekey's error.
	collider, err := st.Create(ctx, &sessionsv1.Session{Profile: "dest", Source: "cli", Title: "Shared Title"})
	if err != nil {
		t.Fatal(err)
	}
	movTitleErr := st.Movable(ctx, "work", "dest")
	rekeyTitleErr := st.Rekey(ctx, "work", "dest")
	if movTitleErr == nil || rekeyTitleErr == nil || movTitleErr.Error() != rekeyTitleErr.Error() || !strings.Contains(movTitleErr.Error(), "Shared Title") {
		t.Fatalf("title collision Movable=%v Rekey=%v, want matching title collision error", movTitleErr, rekeyTitleErr)
	}
	assertUnchanged("title collision")
	if _, err := st.Delete(ctx, collider.GetId()); err != nil {
		t.Fatal(err)
	}

	// Route collision matches Rekey's error.
	fencedExec(t, st, `INSERT INTO gateway_routing (scope, session_key, entry_json, updated_at) VALUES
		('', 'agent:work:telegram:dm:1', '{"session_id":"a"}', 1),
		('', 'agent:dest:telegram:dm:1', '{"session_id":"b"}', 1)`)
	movRouteErr := st.Movable(ctx, "work", "dest")
	rekeyRouteErr := st.Rekey(ctx, "work", "dest")
	if movRouteErr == nil || rekeyRouteErr == nil || movRouteErr.Error() != rekeyRouteErr.Error() || !strings.Contains(movRouteErr.Error(), "both profiles have route") {
		t.Fatalf("route collision Movable=%v Rekey=%v, want matching route collision error", movRouteErr, rekeyRouteErr)
	}
	assertUnchanged("route collision")
	fencedExec(t, st, `DELETE FROM gateway_routing WHERE session_key = 'agent:dest:telegram:dm:1'`)

	// After passing Movable, Rekey succeeds and moves the profile's sessions.
	if err := st.Movable(ctx, "work", "dest"); err != nil {
		t.Fatalf("Movable after clearing obstacles = %v, want nil", err)
	}
	assertUnchanged("passing Movable before Rekey")
	if err := st.Rekey(ctx, "work", "dest"); err != nil {
		t.Fatalf("Rekey after passing Movable = %v", err)
	}
	if got := fencedText(t, st, `SELECT profile FROM sessions WHERE id = ?`, id); got != "dest" {
		t.Fatalf("profile after Rekey = %q, want dest", got)
	}
}
