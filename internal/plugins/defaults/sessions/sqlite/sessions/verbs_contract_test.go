package sessions

import (
	"slices"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// messagesContractDialogue appends u1, a1, u2, a2, u3, a3 to a new session and returns the messages in order.
func messagesContractDialogue(t *testing.T) (*store, string, []*sessionsv1.Message) {
	t.Helper()
	var list []*sessionsv1.Message
	for _, text := range []string{"u1", "a1", "u2", "a2", "u3", "a3"} {
		r := sessionsv1.Role_ROLE_USER
		if text[0] == 'a' {
			r = sessionsv1.Role_ROLE_ASSISTANT
		}
		list = append(list, plainMessage(r, text))
	}
	st, id := pruneOwned(t, list...)
	return st, id, list
}

// messagesContractRewindFrom deactivates active rows from `from` onward individually, matching upstream rewind_from.
func messagesContractRewindFrom(t *testing.T, st *store, id string, from int64) {
	t.Helper()
	ids, err := st.ActiveIDs(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range ids {
		if row < from {
			continue
		}
		if held, err := st.Deactivate(t.Context(), id, row); err != nil || !held {
			t.Fatalf("Deactivate(%d) failed: %v", row, err)
		}
	}
}

// A failed Replace leaves rows, states, and counts unchanged in every mode (upstream
// test_a_replace_with_a_row_that_cannot_be_stored_changes_nothing).
func TestReplaceWithAMessageThatCannotBeStoredChangesNothing(t *testing.T) {
	t.Parallel()
	for _, mode := range []sessions.ReplaceMode{sessions.ReplaceAll, sessions.ReplaceLive, sessions.ReplaceArchive} {
		st, id := pruneOwned(t, plainMessage(sessionsv1.Role_ROLE_USER, "old-user"),
			&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "old-assistant", ToolCalls: messagesContractCalls(1, "old")})
		before := rowsAll(t, st, id)
		err := st.Replace(t.Context(), id, mode, false, []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "new-user"),
			{Role: sessionsv1.Role_ROLE_ASSISTANT, Merged: -1}})
		if err == nil {
			t.Fatalf("mode %d accepted invalid replacement message", mode)
		}
		messagesContractSame(t, st, id, before, "failed replacement")
		if messages, calls := rowsCounts(t, st, id); messages != 2 || calls != 1 {
			t.Errorf("after failed replacement in mode %d: counts = (%d, %d), want (2, 1)", mode, messages, calls)
		}
	}
}

// Replace stores independent copies of caller messages (upstream
// test_changing_a_written_message_afterwards_changes_nothing_stored, replace_transcript case).
func TestReplaceKeepsItsOwnCopyOfTheMessages(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t)
	m := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "as written", ToolCalls: messagesContractCalls(1, "n")}
	if err := st.Replace(t.Context(), id, sessions.ReplaceAll, false, []*sessionsv1.Message{m}); err != nil {
		t.Fatal(err)
	}
	m.Text, m.ToolCalls[0].Name = "changed", "changed"
	stored := messagesContractModel(t, st, id)
	if len(stored) != 1 || stored[0].GetText() != "as written" || stored[0].GetToolCalls()[0].GetName() != "terminal" {
		t.Errorf("post-write mutation affected stored message: %v", stored)
	}
}

// ActiveIDs tracks active row IDs across rewinds, compactions, and missing sessions (upstream
// test_active_message_ids_are_the_live_rows_in_order).
func TestActiveIDsFollowRewindsAndCompactions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, list := messagesContractDialogue(t)
	if ids, err := st.ActiveIDs(ctx, id); err != nil || !slices.Equal(ids, rowIDList(list)) {
		t.Fatalf("ActiveIDs = %v (%v), want %v", ids, err, rowIDList(list))
	}
	messagesContractRewindFrom(t, st, id, list[4].GetId())
	if ids, err := st.ActiveIDs(ctx, id); err != nil || !slices.Equal(ids, rowIDList(list[:4])) {
		t.Fatalf("ActiveIDs after rewind = %v (%v), want %v", ids, err, rowIDList(list[:4]))
	}
	watermark, err := st.Watermark(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	summary := plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "SUMMARY")
	if err := st.Compact(ctx, id, watermark, revisionOf(t, st, id), []*sessionsv1.Message{summary}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if ids, err := st.ActiveIDs(ctx, id); err != nil || !slices.Equal(ids, []int64{summary.GetId()}) {
		t.Errorf("ActiveIDs after compaction = %v (%v), want [%d]", ids, err, summary.GetId())
	}
	if ids, err := st.ActiveIDs(ctx, "nobody"); err != nil || len(ids) != 0 {
		t.Errorf("ActiveIDs on missing session = %v (%v), want empty", ids, err)
	}
}

// LatestRow skips inactive rows (upstream test_latest_row_id_ignores_inactive_rows).
func TestLatestRowPassesOverRewoundRows(t *testing.T) {
	t.Parallel()
	st, id, list := messagesContractDialogue(t)
	messagesContractRewindFrom(t, st, id, list[2].GetId())
	if got, err := st.LatestRow(t.Context(), id, sessionsv1.Role_ROLE_USER, 0, true); err != nil || got != list[0].GetId() {
		t.Errorf("LatestRow(USER) = %d (%v), want %d", got, err, list[0].GetId())
	}
	if got, err := st.LatestRow(t.Context(), id, sessionsv1.Role_ROLE_ASSISTANT, 0, true); err != nil || got != list[1].GetId() {
		t.Errorf("LatestRow(ASSISTANT) = %d (%v), want %d", got, err, list[1].GetId())
	}
}

// PullRequests scans tool rows across all visibilities and requested sessions case-insensitively,
// deduplicating empty and repeated IDs (upstream test_find_pr_url_hits_loose_scan).
func TestPullRequestsScanToolRowsOfEveryState(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id := pruneOwned(t)
	other := ownedTestSession(t, st)
	opened := resultMessage("a", "opened https://github.com/o/r/pull/2")
	shouted := resultMessage("b", "OPENED HTTPS://GITHUB.COM/O/R/PULL/3")
	later := resultMessage("d", "https://github.com/o/r/pull/4 after")
	target := plainMessage(sessionsv1.Role_ROLE_USER, "x")
	if err := st.Append(ctx, id, plainMessage(sessionsv1.Role_ROLE_USER, "see https://github.com/o/r/pull/1"), opened); err != nil {
		t.Fatal(err)
	}
	if err := st.Append(ctx, other, shouted); err != nil {
		t.Fatal(err)
	}
	if err := st.Append(ctx, id, resultMessage("c", "no link here"), target, later); err != nil {
		t.Fatal(err)
	}
	messagesContractRewindFrom(t, st, id, target.GetId())
	hits, err := st.PullRequests(ctx, []string{id, "", other, id})
	if err != nil {
		t.Fatal(err)
	}
	want := []sessions.PullHit{{Session: id, Text: opened.GetText()}, {Session: other, Text: shouted.GetText()}, {Session: id, Text: later.GetText()}}
	if !slices.Equal(hits, want) {
		t.Errorf("PullRequests = %v, want %v", hits, want)
	}
	if hits, err := st.PullRequests(ctx, nil); err != nil || len(hits) != 0 {
		t.Errorf("PullRequests(nil) = %v (%v), want empty", hits, err)
	}
}

// Sessions remain isolated across Deactivate, Replace, and cooldown state. Upstream tests two profile
// scopes with colliding session IDs; icebath stores all profiles in one table keyed by unique session ID
// (upstream test_two_scopes_colliding_session_ids_stay_isolated).
func TestSessionsKeepTheirRowsApart(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	first, second := plainMessage(sessionsv1.Role_ROLE_USER, "sentinel-a"), plainMessage(sessionsv1.Role_ROLE_USER, "sentinel-a-2")
	st, a := pruneOwned(t, first, second)
	b := ownedTestSession(t, st)
	if err := st.Append(ctx, b, plainMessage(sessionsv1.Role_ROLE_USER, "sentinel-b")); err != nil {
		t.Fatal(err)
	}
	st.RecordCooldown(ctx, a, time.Now().Add(time.Hour), "a-only")
	if snapshot, err := st.CooldownSnapshot(ctx, b); err != nil || !snapshot.Present || !snapshot.Until.IsZero() || snapshot.Error != "" {
		t.Errorf("other session cooldown = %+v (%v), want empty", snapshot, err)
	}
	if held, err := st.Deactivate(ctx, b, second.GetId()); err != nil || held {
		t.Errorf("Deactivate across sessions = (%v, %v), want (false, nil)", held, err)
	}
	if got := rowsTexts(messagesContractModel(t, st, a)); !slices.Equal(got, []string{"sentinel-a", "sentinel-a-2"}) {
		t.Errorf("session a messages = %q", got)
	}
	if got := rowsTexts(messagesContractModel(t, st, b)); !slices.Equal(got, []string{"sentinel-b"}) {
		t.Errorf("session b messages = %q", got)
	}
	if turnRewinds(t, st, a) != 0 || turnRewinds(t, st, b) != 0 {
		t.Error("rejected Deactivate incremented rewind count")
	}
	if err := st.Replace(ctx, b, sessions.ReplaceAll, false, []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "b-replaced")}); err != nil {
		t.Fatal(err)
	}
	if got := rowsTexts(messagesContractModel(t, st, a)); !slices.Equal(got, []string{"sentinel-a", "sentinel-a-2"}) {
		t.Errorf("session a messages changed after replacing b: %q", got)
	}
	if got := rowsTexts(messagesContractModel(t, st, b)); !slices.Equal(got, []string{"b-replaced"}) {
		t.Errorf("session b messages = %q, want [b-replaced]", got)
	}
	if messages, _ := rowsCounts(t, st, b); messages != 1 {
		t.Errorf("session b message count = %d, want 1", messages)
	}
}
