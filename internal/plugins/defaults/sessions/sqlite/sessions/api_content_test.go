package sessions

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Model-facing text updates only an active user row in the session if its stored text matches, and increments the transcript revision.
// Mismatched text, other roles, rewound rows, other sessions, and non-positive row IDs make no changes (upstream
// test_message_verbs_contract.py:138).
func TestSetSentStampsOneUserRow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id := pruneOwned(t, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "u1"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "a1"}, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "u2"})
	rows := pruneRows(t, st, id, sessions.Model)
	other, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	revision := mendRevision(t, st, id)
	for _, c := range []struct {
		session string
		message int64
		text    string
	}{
		{id, rows[2].GetId(), "u1"},
		{id, rows[1].GetId(), "a1"},
		{other.GetId(), rows[2].GetId(), "u2"},
		{id, 0, "u2"},
		{"", rows[2].GetId(), "u2"},
	} {
		if changed, err := st.SetSent(ctx, c.session, c.message, c.text, "sent"); err != nil || changed {
			t.Errorf("SetSent(%q, %d, %q) = %v, %v, want nothing changed", c.session, c.message, c.text, changed, err)
		}
	}
	if mendRevision(t, st, id) != revision {
		t.Fatal("refused stamp changed the revision")
	}
	if changed, err := st.SetSent(ctx, id, rows[2].GetId(), "u2", "u2 [api]"); err != nil || !changed {
		t.Fatalf("SetSent = %v, %v", changed, err)
	}
	stored := pruneRows(t, st, id, sessions.Model)
	if stored[2].GetSent() != "u2 [api]" || stored[0].GetSent() != "" || mendRevision(t, st, id) == revision {
		t.Fatalf("rows contain %q and %q", stored[0].GetSent(), stored[2].GetSent())
	}
	if _, err := st.Deactivate(ctx, id, rows[0].GetId()); err != nil {
		t.Fatal(err)
	}
	if changed, err := st.SetSent(ctx, id, rows[0].GetId(), "u1", "late"); err != nil || changed {
		t.Errorf("stamp on rewound row = %v, %v", changed, err)
	}
}

// SetSent targets a specific row ID, leaving earlier duplicate user rows, missing IDs, and compacted rows unchanged (upstream
// test_api_content_row_addressed_backfill.py).
func TestSetSentLeavesEveryOtherRowAlone(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id := pruneOwned(t, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "ok", Sent: "ok\n\nTURN-1"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "reply"}, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "ok"})
	rows := pruneRows(t, st, id, sessions.Model)
	if changed, err := st.SetSent(ctx, id, rows[2].GetId(), "ok", "ok\n\nTURN-2"); err != nil || !changed {
		t.Fatalf("SetSent = %v, %v", changed, err)
	}
	if stored := pruneRows(t, st, id, sessions.Model); stored[0].GetSent() != "ok\n\nTURN-1" || stored[2].GetSent() != "ok\n\nTURN-2" {
		t.Fatalf("rows contain %q and %q", stored[0].GetSent(), stored[2].GetSent())
	}
	if changed, err := st.SetSent(ctx, id, rows[2].GetId()+999, "ok", "x"); err != nil || changed {
		t.Errorf("stamp on unknown row = %v, %v", changed, err)
	}
	pruneExec(t, st, `UPDATE messages SET active = 0, compacted = 1 WHERE id = ?`, rows[2].GetId())
	if changed, err := st.SetSent(ctx, id, rows[2].GetId(), "ok", "x"); err != nil || changed {
		t.Errorf("stamp on compacted row = %v, %v", changed, err)
	}
	if sent := fencedText(t, st, `SELECT api_content FROM messages WHERE id = ?`, rows[2].GetId()); sent != "ok\n\nTURN-2" {
		t.Errorf("compacted row contains sent text %q", sent)
	}
}

// Sent text is stored as UTF-8, replacing any lone surrogate bytes with the Unicode replacement character (upstream
// test_set_latest_user_api_content_survives_lone_surrogate).
func TestSetLatestSentStoresALoneSurrogateAsText(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "turn text"})
	if changed, err := st.SetLatestSent(t.Context(), id, "turn text", "scraped \xed\xa0\xb5 price"); err != nil || !changed {
		t.Fatalf("SetLatestSent = %v, %v", changed, err)
	}
	if sent := pruneRows(t, st, id, sessions.Model)[0].GetSent(); sent != "scraped � price" {
		t.Errorf("the row contains the sent text %q", sent)
	}
}

// SetLatestSent updates only the newest active user row when its text matches, leaving earlier rows untouched.
func TestSetLatestSentStampsTheNewestUserRow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id := pruneOwned(t, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "ok"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "sure"}, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "next"})
	if changed, err := st.SetLatestSent(ctx, id, "ok", "ok [api]"); err != nil || changed {
		t.Fatalf("stamp on older row = %v, %v", changed, err)
	}
	if changed, err := st.SetLatestSent(ctx, id, "next", "next [api]"); err != nil || !changed {
		t.Fatalf("SetLatestSent = %v, %v", changed, err)
	}
	stored := pruneRows(t, st, id, sessions.Model)
	if stored[0].GetSent() != "" || stored[2].GetSent() != "next [api]" {
		t.Errorf("rows contain %q and %q", stored[0].GetSent(), stored[2].GetSent())
	}
	if changed, err := st.SetLatestSent(ctx, "", "next", "x"); err != nil || changed {
		t.Errorf("stamp with empty session ID = %v, %v", changed, err)
	}
}

// An empty sent string clears api_content back to NULL, matching insert behavior for unset sent text.
func TestSetSentStoresAnEmptySentTextAsNone(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id := pruneOwned(t, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "u", Sent: "u [api]"})
	row := pruneRows(t, st, id, sessions.Model)[0]
	if changed, err := st.SetSent(ctx, id, row.GetId(), "u", ""); err != nil || !changed {
		t.Fatalf("SetSent = %v, %v", changed, err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM messages WHERE id = ? AND api_content IS NULL`, row.GetId()); n != 1 {
		t.Errorf("cleared api_content is not NULL")
	}
	if changed, err := st.SetLatestSent(ctx, id, "u", ""); err != nil || !changed {
		t.Fatalf("SetLatestSent = %v, %v", changed, err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM messages WHERE id = ? AND api_content IS NULL`, row.GetId()); n != 1 {
		t.Errorf("api_content cleared by SetLatestSent is not NULL")
	}
}
