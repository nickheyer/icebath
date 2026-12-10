package sessions

import (
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Restamp stores its own copy of the metadata it takes: changing a nested value of the map afterwards leaves the stored metadata as it
// was (upstream test_changing_display_metadata_after_restamping_it_changes_nothing_stored)
func TestRestampKeepsItsOwnCopyOfTheMetadata(t *testing.T) {
	t.Parallel()
	row := plainMessage(sessionsv1.Role_ROLE_USER, "plain")
	st, id := pruneOwned(t, row)
	nested := map[string]any{"k": 1}
	if stamped, err := st.Restamp(t.Context(), id, sessionsv1.Role_ROLE_USER, "plain", "note", map[string]any{"nested": nested}); err != nil || !stamped {
		t.Fatalf("the restamp answered %v, %v", stamped, err)
	}
	nested["k"] = 2
	if _, _, display, metadata := editsRow(t, st, row.GetId()); display != "note" || metadata != `{"nested":{"k":1}}` {
		t.Errorf("the row reads the kind %q with %s", display, metadata)
	}
}

// Restamp passes over a newer matching row that a rewind took back and stamps the newest active one, a match that only a rewound row has
// stamps nothing, and the stamp changes nothing the model reads (upstream
// test_set_latest_matching_message_display_kind_stamps_the_newest_active_match_only)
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
		t.Fatalf("the restamp answered %v, %v", stamped, err)
	}
	for _, c := range []struct {
		row      int64
		display  string
		metadata string
	}{{older.GetId(), "", ""}, {newer.GetId(), "synthesized", `{"producer":"cron"}`}, {ask.GetId(), "", ""}, {after.GetId(), "", ""}} {
		if _, _, display, metadata := editsRow(t, st, c.row); display != c.display || metadata != c.metadata {
			t.Errorf("the row %d reads the kind %q with %q, want %q with %q", c.row, display, metadata, c.display, c.metadata)
		}
	}
	if stamped, err := st.Restamp(ctx, id, sessionsv1.Role_ROLE_USER, "same text", "x", nil); err != nil || stamped {
		t.Errorf("a restamp that only a rewound user row matches answered %v, %v", stamped, err)
	}
	again, err := st.Conversation(ctx, id, sessions.Model, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rowsTexts(again), rowsTexts(replay)) || !slices.Equal(rowIDList(again), rowIDList(replay)) {
		t.Errorf("after the stamp the model reads %q as %v, want %q as %v", rowsTexts(again), rowIDList(again), rowsTexts(replay), rowIDList(replay))
	}
}

// Icebath counts the session again in every write that takes rows out of the transcript, so a deactivation leaves the counts of the active
// rows at once, a later append adds to them, and a compaction counts what it leaves active. Upstream's deactivation writes no count and
// its counts catch up at the compaction, where they meet Icebath's (upstream test_deactivation_leaves_totals_until_a_recounting_write and
// test_deactivate_messages_by_display_kind_rewinds_only_live_rows_of_the_kind, its counts)
func TestDeactivateCountsTheActiveRows(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	called := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "a1", ToolCalls: messagesContractCalls(2, "d")}
	st, id := pruneOwned(t, plainMessage(sessionsv1.Role_ROLE_USER, "u0"), called, plainMessage(sessionsv1.Role_ROLE_USER, "u2"))
	if held, err := st.Deactivate(ctx, id, called.GetId()); err != nil || !held {
		t.Fatalf("the deactivation answered %v, %v", held, err)
	}
	if messages, calls := rowsCounts(t, st, id); messages != 2 || calls != 0 {
		t.Errorf("after the deactivation the session counts %d messages and %d tool calls, want 2 and 0", messages, calls)
	}
	if err := st.Append(ctx, id, plainMessage(sessionsv1.Role_ROLE_USER, "u3")); err != nil {
		t.Fatal(err)
	}
	if messages, calls := rowsCounts(t, st, id); messages != 3 || calls != 0 {
		t.Errorf("after the append the session counts %d messages and %d tool calls, want 3 and 0", messages, calls)
	}
	if err := st.Compact(ctx, id, 0, revisionOf(t, st, id), []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "summary")}, nil,
		nil); err != nil {
		t.Fatal(err)
	}
	if got := rowsTexts(messagesContractModel(t, st, id)); !slices.Equal(got, []string{"summary", "u0", "u2", "u3"}) {
		t.Errorf("after the compaction the model reads %q", got)
	}
	if messages, calls := rowsCounts(t, st, id); messages != 4 || calls != 0 {
		t.Errorf("after the compaction the session counts %d messages and %d tool calls, want 4 and 0", messages, calls)
	}
	switched := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "switch", Display: "model_switch"}
	if err := st.Append(ctx, id, switched); err != nil {
		t.Fatal(err)
	}
	if n, err := st.DeactivateKind(ctx, id, "model_switch"); err != nil || n != 1 {
		t.Fatalf("the kind deactivated %d rows (%v)", n, err)
	}
	if messages, _ := rowsCounts(t, st, id); messages != 4 {
		t.Errorf("after the kind was deactivated the session counts %d messages, want 4", messages)
	}
}
