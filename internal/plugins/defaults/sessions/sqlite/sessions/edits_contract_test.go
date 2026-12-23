package sessions

import (
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Restamp clones display metadata on write so later caller map mutations do not affect stored metadata.
func TestRestampKeepsItsOwnCopyOfTheMetadata(t *testing.T) {
	t.Parallel()
	row := plainMessage(sessionsv1.Role_ROLE_USER, "plain")
	st, id := pruneOwned(t, row)
	nested := map[string]any{"k": 1}
	if stamped, err := st.Restamp(t.Context(), id, sessionsv1.Role_ROLE_USER, "plain", "note", map[string]any{"nested": nested}); err != nil || !stamped {
		t.Fatalf("Restamp = %v, %v", stamped, err)
	}
	nested["k"] = 2
	if _, _, display, metadata := editsRow(t, st, row.GetId()); display != "note" || metadata != `{"nested":{"k":1}}` {
		t.Errorf("row kind=%q metadata=%s", display, metadata)
	}
}

// Restamp skips newer rewound matches to stamp the newest active match, returns false if only rewound rows match, and preserves model view.
func TestRestampPassesOverRewoundRows(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	older, newer := plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "same text"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "same text")
	ask, after := plainMessage(sessionsv1.Role_ROLE_USER, "same text"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "same text")
	st, id := pruneOwned(t, older, newer, ask, after)
	messagesContractRewindFrom(t, st, id, ask.GetId())
	replay, err := st.Conversation(ctx, id, sessions.Model, false)
	if err != nil {
		t.Fatal(err)
	}
	if stamped, err := st.Restamp(ctx, id, sessionsv1.Role_ROLE_ASSISTANT, "same text", "synthesized", map[string]any{"producer": "cron"}); err != nil || !stamped {
		t.Fatalf("Restamp = %v, %v", stamped, err)
	}
	for _, c := range []struct {
		row      int64
		display  string
		metadata string
	}{{older.GetId(), "", ""}, {newer.GetId(), "synthesized", `{"producer":"cron"}`}, {ask.GetId(), "", ""}, {after.GetId(), "", ""}} {
		if _, _, display, metadata := editsRow(t, st, c.row); display != c.display || metadata != c.metadata {
			t.Errorf("row %d: kind=%q metadata=%q, want kind=%q metadata=%q", c.row, display, metadata, c.display, c.metadata)
		}
	}
	if stamped, err := st.Restamp(ctx, id, sessionsv1.Role_ROLE_USER, "same text", "x", nil); err != nil || stamped {
		t.Errorf("Restamp matching only rewound row = %v, %v", stamped, err)
	}
	again, err := st.Conversation(ctx, id, sessions.Model, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rowsTexts(again), rowsTexts(replay)) || !slices.Equal(rowIDList(again), rowIDList(replay)) {
		t.Errorf("post-stamp model view = %q (%v), want %q (%v)", rowsTexts(again), rowIDList(again), rowsTexts(replay), rowIDList(replay))
	}
}

// Deactivation immediately recounts active session messages and tool calls across subsequent appends and compactions.
func TestDeactivateCountsTheActiveRows(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	called := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "a1", ToolCalls: messagesContractCalls(2, "d")}
	st, id := pruneOwned(t, plainMessage(sessionsv1.Role_ROLE_USER, "u0"), called, plainMessage(sessionsv1.Role_ROLE_USER, "u2"))
	if held, err := st.Deactivate(ctx, id, called.GetId()); err != nil || !held {
		t.Fatalf("Deactivate = %v, %v", held, err)
	}
	if messages, calls := rowsCounts(t, st, id); messages != 2 || calls != 0 {
		t.Errorf("post-deactivation counts = %d messages, %d tool calls; want 2, 0", messages, calls)
	}
	if err := st.Append(ctx, id, plainMessage(sessionsv1.Role_ROLE_USER, "u3")); err != nil {
		t.Fatal(err)
	}
	if messages, calls := rowsCounts(t, st, id); messages != 3 || calls != 0 {
		t.Errorf("post-append counts = %d messages, %d tool calls; want 3, 0", messages, calls)
	}
	if err := st.Compact(ctx, id, 0, revisionOf(t, st, id), []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "summary")}, nil,
		nil); err != nil {
		t.Fatal(err)
	}
	if got := rowsTexts(messagesContractModel(t, st, id)); !slices.Equal(got, []string{"summary", "u0", "u2", "u3"}) {
		t.Errorf("post-compaction model = %q", got)
	}
	if messages, calls := rowsCounts(t, st, id); messages != 4 || calls != 0 {
		t.Errorf("post-compaction counts = %d messages, %d tool calls; want 4, 0", messages, calls)
	}
	switched := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "switch", Display: "model_switch"}
	if err := st.Append(ctx, id, switched); err != nil {
		t.Fatal(err)
	}
	if n, err := st.DeactivateKind(ctx, id, "model_switch"); err != nil || n != 1 {
		t.Fatalf("DeactivateKind = %d (%v)", n, err)
	}
	if messages, _ := rowsCounts(t, st, id); messages != 4 {
		t.Errorf("post-DeactivateKind count = %d messages, want 4", messages)
	}
}
