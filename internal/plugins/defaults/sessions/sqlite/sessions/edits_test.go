package sessions

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// editsRow reads content, api_content, display_kind, and display_metadata for a message row.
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

// SetUserText updates an active user message's content, merges metadata (nil keys delete, non-nil patch clears api_content), and bumps transcript revision.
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
		t.Fatalf("SetUserText(nil) = %v, %v", changed, err)
	}
	if text, sentText, _, _ := editsRow(t, st, sent.GetId()); text != "second, expanded" || sentText != "second with a recall" {
		t.Errorf("without metadata: text=%q api_content=%q, want updated text and preserved api_content", text, sentText)
	}
	if moved := revisionOf(t, st, id); moved == revision {
		t.Error("SetUserText did not increment transcript revision")
	}
	if changed, err := st.SetUserText(ctx, id, sent.GetId(), "second, final", map[string]any{"typed": "second"}); err != nil || !changed {
		t.Fatalf("SetUserText(metadata) = %v, %v", changed, err)
	}
	if text, sentText, _, metadata := editsRow(t, st, sent.GetId()); text != "second, final" || sentText != "" || metadata != `{"typed":"second"}` {
		t.Errorf("with metadata: text=%q api_content=%q metadata=%s", text, sentText, metadata)
	}
	if changed, err := st.SetUserText(ctx, id, refused.GetId(), "ask again", map[string]any{"typed": "ask"}); err != nil || !changed {
		t.Fatalf("SetUserText on refused row = %v, %v", changed, err)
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
		t.Errorf("metadata merge dropped refusal notice: %q", stored.GetRefused())
	}
	if changed, err := st.SetUserText(ctx, id, sent.GetId(), "second, final", map[string]any{"typed": nil}); err != nil || !changed {
		t.Fatalf("SetUserText removing metadata key = %v, %v", changed, err)
	}
	if _, _, _, metadata := editsRow(t, st, sent.GetId()); metadata != "" {
		t.Errorf("null metadata value retained metadata %s", metadata)
	}
	// Empty metadata preserves existing metadata while still clearing api_content, matching session.user_content.
	fencedExec(t, st, `UPDATE messages SET api_content = ? WHERE id = ?`, "ask with a recall", refused.GetId())
	_, _, _, kept := editsRow(t, st, refused.GetId())
	if changed, err := st.SetUserText(ctx, id, refused.GetId(), "ask once more", map[string]any{}); err != nil || !changed {
		t.Fatalf("SetUserText(empty map) = %v, %v", changed, err)
	}
	if text, sentText, _, metadata := editsRow(t, st, refused.GetId()); text != "ask once more" || sentText != "" || kept == "" || metadata != kept {
		t.Errorf("with empty map: text=%q api_content=%q metadata=%s, want preserved metadata %s and cleared api_content", text, sentText,
			metadata, kept)
	}
	// Invalid UTF-8 bytes are normalized to the replacement character identically to insertion.
	if changed, err := st.SetUserText(ctx, id, sent.GetId(), "second \xff byte", nil); err != nil || !changed {
		t.Fatalf("SetUserText with invalid UTF-8 = %v, %v", changed, err)
	}
	if text, _, _, _ := editsRow(t, st, sent.GetId()); text != "second \xef\xbf\xbd byte" {
		t.Errorf("invalid UTF-8 stored as %q", text)
	}
	for _, c := range []struct {
		session string
		message int64
	}{{id, reply.GetId()}, {id, elsewhere.GetId()}, {id, 0}, {"", sent.GetId()}, {"nobody", sent.GetId()}} {
		if changed, err := st.SetUserText(ctx, c.session, c.message, "nope", nil); err != nil || changed {
			t.Errorf("SetUserText(%q, %d) = %v, %v", c.session, c.message, changed, err)
		}
	}
	if _, err := st.Rewind(ctx, id, sent.GetId()); err != nil {
		t.Fatal(err)
	}
	if changed, err := st.SetUserText(ctx, id, sent.GetId(), "nope", nil); err != nil || changed {
		t.Errorf("SetUserText on rewound row = %v, %v", changed, err)
	}
	if text, _, _, _ := editsRow(t, st, elsewhere.GetId()); text != "elsewhere" {
		t.Errorf("other session row text = %q", text)
	}
	if _, err := st.SetUserText(ctx, id, refused.GetId(), "x", map[string]any{"bad": func() {}}); err == nil {
		t.Error("non-JSON metadata succeeded")
	} else if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams {
		t.Errorf("non-JSON metadata error = %v", err)
	}
}

// Deactivate marks one session row inactive without deleting it, ignores already-inactive or foreign rows without bumping revision,
// and recounts messages; DeactivateKind does the same across active rows matching a display kind.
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
		t.Errorf("DeactivateKind = %d (%v), want 1 active row", n, err)
	}
	if n, err := st.DeactivateKind(ctx, id, "model_switch"); err != nil || n != 0 {
		t.Errorf("second DeactivateKind = %d (%v), want 0", n, err)
	}
	for _, c := range [][2]string{{id, ""}, {"", "model_switch"}, {"nobody", "model_switch"}} {
		if n, err := st.DeactivateKind(ctx, c[0], c[1]); err != nil || n != 0 {
			t.Errorf("DeactivateKind(%q, %q) = %d (%v)", c[0], c[1], n, err)
		}
	}
	if messages, _ := rowsCounts(t, st, id); messages != 2 {
		t.Errorf("session message count = %d, want 2", messages)
	}
	if held, err := st.Deactivate(ctx, id, reply.GetId()); err != nil || !held {
		t.Fatalf("Deactivate(reply) = %v, %v", held, err)
	}
	revision := revisionOf(t, st, id)
	if held, err := st.Deactivate(ctx, id, reply.GetId()); err != nil || !held {
		t.Errorf("Deactivate on inactive row = %v, %v", held, err)
	}
	if revisionOf(t, st, id) != revision {
		t.Error("Deactivate on inactive row incremented revision")
	}
	for _, c := range []struct {
		session string
		message int64
	}{{id, elsewhere.GetId()}, {id, 0}, {"", ask.GetId()}, {"nobody", ask.GetId()}} {
		if held, err := st.Deactivate(ctx, c.session, c.message); err != nil || held {
			t.Errorf("Deactivate(%q, %d) = %v, %v", c.session, c.message, held, err)
		}
	}
	all := rowsAll(t, st, id)
	if len(all) != 4 || !all[1].GetRemoved() || !all[2].GetRemoved() || all[0].GetRemoved() {
		t.Errorf("session rows = %v removed=%v %v %v", rowsTexts(all), all[0].GetRemoved(), all[1].GetRemoved(), all[2].GetRemoved())
	}
	if messages, _ := rowsCounts(t, st, id); messages != 1 {
		t.Errorf("session message count = %d, want 1", messages)
	}
	if model, err := st.Messages(ctx, other, sessions.Model); err != nil || len(model) != 1 {
		t.Errorf("other session active rows = %d (%v)", len(model), err)
	}
}

// Restamp sets display_kind and replaces display_metadata on the newest active row matching role and content, returning false on empty args or no match.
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
		t.Fatalf("Restamp = %v, %v", stamped, err)
	}
	if _, _, display, metadata := editsRow(t, st, newer.GetId()); display != "final" || metadata != `{"by":"goal"}` {
		t.Errorf("newest row = kind=%q metadata=%s", display, metadata)
	}
	for _, row := range []int64{older.GetId(), ask.GetId()} {
		if _, _, display, metadata := editsRow(t, st, row); display != "" || metadata != "" {
			t.Errorf("row %d mutated to kind=%q metadata=%s", row, display, metadata)
		}
	}
	if revisionOf(t, st, id) == revision {
		t.Error("Restamp did not increment transcript revision")
	}
	if stamped, err := st.Restamp(ctx, id, sessionsv1.Role_ROLE_ASSISTANT, "done", "final", nil); err != nil || !stamped {
		t.Fatalf("Restamp without metadata = %v, %v", stamped, err)
	}
	if _, _, display, metadata := editsRow(t, st, newer.GetId()); display != "final" || metadata != "" {
		t.Errorf("after clearing metadata: kind=%q metadata=%s", display, metadata)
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
			t.Errorf("Restamp(%q, %q, %q, %q) = %v, %v", c.role, c.text, c.display, c.session, stamped, err)
		}
	}
}

// Edit methods fail without modifying state when the target session is owned by another live process.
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
			t.Errorf("%s on foreign session = %v", what, err)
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
		t.Errorf("refused edits mutated row to %q kind=%q", text, display)
	}
	if ids, err := st.ActiveIDs(ctx, id); err != nil || len(ids) != 1 {
		t.Errorf("refused edits left active rows %v (%v)", ids, err)
	}
}
