package sessions

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// editsRow reads the text, the text sent to the model, the display kind and the display metadata of one row
func editsRow(t *testing.T, st *store, row int64) (text, sent, display, metadata string) {
	t.Helper()
	if err := st.readRetrying(t.Context(), func(db *sql.DB) error {
		return db.QueryRowContext(t.Context(), `SELECT COALESCE(content, ''), COALESCE(api_content, ''), COALESCE(display_kind, ''),
			COALESCE(display_metadata, '') FROM messages WHERE id = ?`, row).Scan(&text, &sent, &display, &metadata)
	}); err != nil {
		t.Fatal(err)
	}
	return text, sent, display, metadata
}

// SetUserText rewrites one active user row of the session and nothing else, and with metadata merges it into the display metadata, where
// a null value removes a key and the keys another writer set stay, and clears the text sent to the model. Each rewrite moves the revision
func TestSetUserTextRewritesOneActiveUserRow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id, other := ownedTestSession(t, st), ownedTestSession(t, st)
	refused := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "ask", Refused: "The model refused this."}
	reply := plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "reply")
	sent := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "second", Sent: "second with a recall"}
	if err := st.Append(ctx, id, refused, reply, sent); err != nil {
		t.Fatal(err)
	}
	elsewhere := plainMessage(sessionsv1.Role_ROLE_USER, "elsewhere")
	if err := st.Append(ctx, other, elsewhere); err != nil {
		t.Fatal(err)
	}
	revision := revisionOf(t, st, id)
	if changed, err := st.SetUserText(ctx, id, sent.GetId(), "second, expanded", nil); err != nil || !changed {
		t.Fatalf("the rewrite of a user row answered %v, %v", changed, err)
	}
	if text, sentText, _, _ := editsRow(t, st, sent.GetId()); text != "second, expanded" || sentText != "second with a recall" {
		t.Errorf("without metadata the row reads %q sent as %q, want the new text and the sent text kept", text, sentText)
	}
	if moved := revisionOf(t, st, id); moved == revision {
		t.Error("the rewrite did not move the transcript revision")
	}
	if changed, err := st.SetUserText(ctx, id, sent.GetId(), "second, final", map[string]any{"typed": "second"}); err != nil || !changed {
		t.Fatalf("the rewrite with metadata answered %v, %v", changed, err)
	}
	if text, sentText, _, metadata := editsRow(t, st, sent.GetId()); text != "second, final" || sentText != "" || metadata != `{"typed":"second"}` {
		t.Errorf("with metadata the row reads %q sent as %q with %s", text, sentText, metadata)
	}
	if changed, err := st.SetUserText(ctx, id, refused.GetId(), "ask again", map[string]any{"typed": "ask"}); err != nil || !changed {
		t.Fatalf("the rewrite of the refused row answered %v, %v", changed, err)
	}
	var stored *sessionsv1.Message
	if err := st.readRetrying(ctx, func(db *sql.DB) error {
		var err error
		stored, err = one(ctx, db, refused.GetId())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if stored.GetRefused() != "The model refused this." {
		t.Errorf("the merge dropped the refusal notice another writer set: %q", stored.GetRefused())
	}
	if changed, err := st.SetUserText(ctx, id, sent.GetId(), "second, final", map[string]any{"typed": nil}); err != nil || !changed {
		t.Fatalf("the rewrite that removes a key answered %v, %v", changed, err)
	}
	if _, _, _, metadata := editsRow(t, st, sent.GetId()); metadata != "" {
		t.Errorf("a null value left the metadata %s", metadata)
	}
	// Empty metadata merges nothing into the metadata the row holds, and still clears the text the model was sent, as session.user_content
	// does with an empty patch
	fencedExec(t, st, `UPDATE messages SET api_content = ? WHERE id = ?`, "ask with a recall", refused.GetId())
	_, _, _, kept := editsRow(t, st, refused.GetId())
	if changed, err := st.SetUserText(ctx, id, refused.GetId(), "ask once more", map[string]any{}); err != nil || !changed {
		t.Fatalf("the rewrite with empty metadata answered %v, %v", changed, err)
	}
	if text, sentText, _, metadata := editsRow(t, st, refused.GetId()); text != "ask once more" || sentText != "" || kept == "" || metadata != kept {
		t.Errorf("with empty metadata the row reads %q sent as %q with %s, want the metadata %s kept and the sent text cleared", text, sentText,
			metadata, kept)
	}
	// Bytes that are no UTF-8 are stored as the replacement character, as insert stores them, so a later match of the text finds the row
	if changed, err := st.SetUserText(ctx, id, sent.GetId(), "second \xff byte", nil); err != nil || !changed {
		t.Fatalf("the rewrite with bytes that are no UTF-8 answered %v, %v", changed, err)
	}
	if text, _, _, _ := editsRow(t, st, sent.GetId()); text != "second \xef\xbf\xbd byte" {
		t.Errorf("the bytes that are no UTF-8 were stored as %q", text)
	}
	for _, c := range []struct {
		session string
		message int64
	}{{id, reply.GetId()}, {id, elsewhere.GetId()}, {id, 0}, {"", sent.GetId()}, {"nobody", sent.GetId()}} {
		if changed, err := st.SetUserText(ctx, c.session, c.message, "nope", nil); err != nil || changed {
			t.Errorf("the rewrite of row %d in %q answered %v, %v", c.message, c.session, changed, err)
		}
	}
	if _, err := st.Rewind(ctx, id, sent.GetId()); err != nil {
		t.Fatal(err)
	}
	if changed, err := st.SetUserText(ctx, id, sent.GetId(), "nope", nil); err != nil || changed {
		t.Errorf("the rewrite of a rewound row answered %v, %v", changed, err)
	}
	if text, _, _, _ := editsRow(t, st, elsewhere.GetId()); text != "elsewhere" {
		t.Errorf("another session's row reads %q", text)
	}
	if _, err := st.SetUserText(ctx, id, refused.GetId(), "x", map[string]any{"bad": func() {}}); err == nil {
		t.Error("metadata that is not JSON was stored")
	} else if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams {
		t.Errorf("metadata that is not JSON answered %v", err)
	}
}

// Deactivate takes one row of the session out of the transcript and keeps it stored, leaves an inactive row as it is without moving the
// revision, and answers false outside the session. DeactivateKind does it for every active row of a display kind and counts them. Both
// count the session's messages again
func TestDeactivateTakesRowsOutOfTheTranscript(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id, other := ownedTestSession(t, st), ownedTestSession(t, st)
	ask, reply := plainMessage(sessionsv1.Role_ROLE_USER, "ask"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "reply")
	first := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "switch 1", Display: "model_switch"}
	second := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "switch 2", Display: "model_switch"}
	if err := st.Append(ctx, id, ask, reply, first, second); err != nil {
		t.Fatal(err)
	}
	elsewhere := plainMessage(sessionsv1.Role_ROLE_USER, "elsewhere")
	if err := st.Append(ctx, other, elsewhere); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Rewind(ctx, id, second.GetId()); err != nil {
		t.Fatal(err)
	}
	if n, err := st.DeactivateKind(ctx, id, "model_switch"); err != nil || n != 1 {
		t.Errorf("the kind deactivated %d rows (%v), want the one active row", n, err)
	}
	if n, err := st.DeactivateKind(ctx, id, "model_switch"); err != nil || n != 0 {
		t.Errorf("the kind deactivated %d rows again (%v)", n, err)
	}
	for _, c := range [][2]string{{id, ""}, {"", "model_switch"}, {"nobody", "model_switch"}} {
		if n, err := st.DeactivateKind(ctx, c[0], c[1]); err != nil || n != 0 {
			t.Errorf("the kind %q of %q deactivated %d rows (%v)", c[1], c[0], n, err)
		}
	}
	if messages, _ := rowsCounts(t, st, id); messages != 2 {
		t.Errorf("the session counts %d messages, want 2", messages)
	}
	if held, err := st.Deactivate(ctx, id, reply.GetId()); err != nil || !held {
		t.Fatalf("the deactivation of the reply answered %v, %v", held, err)
	}
	revision := revisionOf(t, st, id)
	if held, err := st.Deactivate(ctx, id, reply.GetId()); err != nil || !held {
		t.Errorf("the deactivation of an inactive row answered %v, %v", held, err)
	}
	if revisionOf(t, st, id) != revision {
		t.Error("the deactivation of an inactive row moved the revision")
	}
	for _, c := range []struct {
		session string
		message int64
	}{{id, elsewhere.GetId()}, {id, 0}, {"", ask.GetId()}, {"nobody", ask.GetId()}} {
		if held, err := st.Deactivate(ctx, c.session, c.message); err != nil || held {
			t.Errorf("the deactivation of row %d in %q answered %v, %v", c.message, c.session, held, err)
		}
	}
	all := rowsAll(t, st, id)
	if len(all) != 4 || !all[1].GetRemoved() || !all[2].GetRemoved() || all[0].GetRemoved() {
		t.Errorf("the session stores %v with the states %v %v %v", rowsTexts(all), all[0].GetRemoved(), all[1].GetRemoved(), all[2].GetRemoved())
	}
	if messages, _ := rowsCounts(t, st, id); messages != 1 {
		t.Errorf("the session counts %d messages, want 1", messages)
	}
	if model, err := st.Messages(ctx, other, sessions.Model); err != nil || len(model) != 1 {
		t.Errorf("another session reads %d active rows (%v)", len(model), err)
	}
}

// Restamp sets the display kind and replaces the display metadata of the newest active row with the role and exactly the text, and nil
// metadata clears it. Empty arguments and a row that matches nothing answer false
func TestRestampMarksTheNewestMatchingRow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	older, ask, newer := plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "done"), plainMessage(sessionsv1.Role_ROLE_USER, "done"),
		plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "done")
	if err := st.Append(ctx, id, older, ask, newer); err != nil {
		t.Fatal(err)
	}
	revision := revisionOf(t, st, id)
	if stamped, err := st.Restamp(ctx, id, sessionsv1.Role_ROLE_ASSISTANT, "done", "final", map[string]any{"by": "goal"}); err != nil || !stamped {
		t.Fatalf("the restamp answered %v, %v", stamped, err)
	}
	if _, _, display, metadata := editsRow(t, st, newer.GetId()); display != "final" || metadata != `{"by":"goal"}` {
		t.Errorf("the newest row reads the kind %q with %s", display, metadata)
	}
	for _, row := range []int64{older.GetId(), ask.GetId()} {
		if _, _, display, metadata := editsRow(t, st, row); display != "" || metadata != "" {
			t.Errorf("the row %d took the kind %q with %s", row, display, metadata)
		}
	}
	if revisionOf(t, st, id) == revision {
		t.Error("the restamp did not move the revision")
	}
	if stamped, err := st.Restamp(ctx, id, sessionsv1.Role_ROLE_ASSISTANT, "done", "final", nil); err != nil || !stamped {
		t.Fatalf("the restamp without metadata answered %v, %v", stamped, err)
	}
	if _, _, display, metadata := editsRow(t, st, newer.GetId()); display != "final" || metadata != "" {
		t.Errorf("without metadata the row reads the kind %q with %s", display, metadata)
	}
	for _, c := range []struct {
		session, text, display string
		role                   sessionsv1.Role
	}{
		{"", "done", "final", sessionsv1.Role_ROLE_ASSISTANT},
		{id, "", "final", sessionsv1.Role_ROLE_ASSISTANT},
		{id, "done", "", sessionsv1.Role_ROLE_ASSISTANT},
		{id, "done", "final", sessionsv1.Role_ROLE_TOOL},
		{id, "done", "final", sessionsv1.Role_ROLE_UNSPECIFIED},
		{id, "not said", "final", sessionsv1.Role_ROLE_ASSISTANT},
		{"nobody", "done", "final", sessionsv1.Role_ROLE_ASSISTANT},
	} {
		if stamped, err := st.Restamp(ctx, c.session, c.role, c.text, c.display, nil); err != nil || stamped {
			t.Errorf("the restamp of %q %q as %q in %q answered %v, %v", c.role, c.text, c.display, c.session, stamped, err)
		}
	}
}

// Every edit refuses a session that another live process runs, and changes nothing in it
func TestEditsRefuseASessionAnotherProcessRuns(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	theirs, _ := openTestStore(t, dir)
	id := ownedTestSession(t, theirs)
	ask := plainMessage(sessionsv1.Role_ROLE_USER, "ask")
	if err := theirs.Append(ctx, id, ask); err != nil {
		t.Fatal(err)
	}
	refused := func(what string, err error) {
		t.Helper()
		if !errors.As(err, new(*sessions.Elsewhere)) {
			t.Errorf("%s of a session another process runs answered %v", what, err)
		}
	}
	_, err := st.SetUserText(ctx, id, ask.GetId(), "changed", nil)
	refused("a rewrite", err)
	_, err = st.Deactivate(ctx, id, ask.GetId())
	refused("a deactivation", err)
	_, err = st.DeactivateKind(ctx, id, "steer")
	refused("a kind deactivation", err)
	_, err = st.Restamp(ctx, id, sessionsv1.Role_ROLE_USER, "ask", "steer", nil)
	refused("a restamp", err)
	if text, _, display, _ := editsRow(t, st, ask.GetId()); text != "ask" || display != "" {
		t.Errorf("the refused edits left the row %q with the kind %q", text, display)
	}
	if ids, err := st.ActiveIDs(ctx, id); err != nil || len(ids) != 1 {
		t.Errorf("the refused edits left the active rows %v (%v)", ids, err)
	}
}
