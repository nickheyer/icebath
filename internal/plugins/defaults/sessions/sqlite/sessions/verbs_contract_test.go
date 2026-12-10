package sessions

import (
	"slices"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// messagesContractDialogue appends u1 a1 u2 a2 u3 a3 to a new session and returns the session with the messages in order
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

// messagesContractRewindFrom takes every active row of the session from the row on out of the transcript, one deactivation each, the way
// the upstream contract's rewind_from leaves them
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
			t.Fatalf("the row %d was not deactivated: %v", row, err)
		}
	}
}

// A replacement with a message the store can't store fails whole in every mode: the rows, their states and the counts stay as they were
// (upstream test_a_replace_with_a_row_that_cannot_be_stored_changes_nothing)
func TestReplaceWithAMessageThatCannotBeStoredChangesNothing(t *testing.T) {
	t.Parallel()
	for _, mode := range []sessions.ReplaceMode{sessions.ReplaceAll, sessions.ReplaceLive, sessions.ReplaceArchive} {
		st, id := pruneOwned(t, plainMessage(sessionsv1.Role_ROLE_USER, "old-user"),
			&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "old-assistant", ToolCalls: messagesContractCalls(1, "old")})
		before := rowsAll(t, st, id)
		err := st.Replace(t.Context(), id, mode, false, []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "new-user"),
			{Role: sessionsv1.Role_ROLE_ASSISTANT, Merged: -1}})
		if err == nil {
			t.Fatalf("mode %d stored a replacement with a message that can't be stored", mode)
		}
		messagesContractSame(t, st, id, before, "the failed replacement")
		if messages, calls := rowsCounts(t, st, id); messages != 2 || calls != 1 {
			t.Errorf("after the failed replacement of mode %d the session counts %d messages and %d tool calls, want 2 and 1", mode, messages, calls)
		}
	}
}

// The store keeps its own copy of a replacement: changing a message after Replace stored it leaves the stored row as written (upstream
// test_changing_a_written_message_afterwards_changes_nothing_stored, the replace_transcript arm)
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
		t.Errorf("a change after the replacement reads back as %v", stored)
	}
}

// The active ids are the live rows in id order: a rewind takes its rows out, a compaction leaves the rows it stored, and a session the
// store does not have has none (upstream test_active_message_ids_are_the_live_rows_in_order)
func TestActiveIDsFollowRewindsAndCompactions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, list := messagesContractDialogue(t)
	if ids, err := st.ActiveIDs(ctx, id); err != nil || !slices.Equal(ids, rowIDList(list)) {
		t.Fatalf("the active ids are %v (%v), want %v", ids, err, rowIDList(list))
	}
	messagesContractRewindFrom(t, st, id, list[4].GetId())
	if ids, err := st.ActiveIDs(ctx, id); err != nil || !slices.Equal(ids, rowIDList(list[:4])) {
		t.Fatalf("after the rewind the active ids are %v (%v), want %v", ids, err, rowIDList(list[:4]))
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
		t.Errorf("after the compaction the active ids are %v (%v), want the summary %d", ids, err, summary.GetId())
	}
	if ids, err := st.ActiveIDs(ctx, "nobody"); err != nil || len(ids) != 0 {
		t.Errorf("a session the store does not have has the active ids %v (%v)", ids, err)
	}
}

// A rewound row is never the latest row of its role: the newest active user row before it is (upstream
// test_latest_row_id_ignores_inactive_rows)
func TestLatestRowPassesOverRewoundRows(t *testing.T) {
	t.Parallel()
	st, id, list := messagesContractDialogue(t)
	messagesContractRewindFrom(t, st, id, list[2].GetId())
	if got, err := st.LatestRow(t.Context(), id, sessionsv1.Role_ROLE_USER, 0, true); err != nil || got != list[0].GetId() {
		t.Errorf("the latest user row is %d (%v), want %d", got, err, list[0].GetId())
	}
	if got, err := st.LatestRow(t.Context(), id, sessionsv1.Role_ROLE_ASSISTANT, 0, true); err != nil || got != list[1].GetId() {
		t.Errorf("the latest reply is %d (%v), want %d", got, err, list[1].GetId())
	}
}

// The pull request scan reads tool rows alone, of every state, whose text names /pull/ in any letter case, oldest first across the
// sessions named, with an empty and a repeated id read once (upstream test_find_pr_url_hits_loose_scan)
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
		t.Errorf("the pull request rows are %v, want %v", hits, want)
	}
	if hits, err := st.PullRequests(ctx, nil); err != nil || len(hits) != 0 {
		t.Errorf("no session gives the pull request rows %v (%v)", hits, err)
	}
}

// Two sessions never reach each other's rows: a deactivation through another session finds nothing and changes nothing, a replacement
// changes its own session alone, and a cooldown one session records is not the other's. Upstream runs this case over two profile scopes
// with colliding session ids; Icebath keeps every profile in one store, where a session id names one session (upstream
// test_two_scopes_colliding_session_ids_stay_isolated)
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
		t.Errorf("the other session has the cooldown %+v (%v), want none", snapshot, err)
	}
	if held, err := st.Deactivate(ctx, b, second.GetId()); err != nil || held {
		t.Errorf("a deactivation of a row through another session answered %v, %v", held, err)
	}
	if got := rowsTexts(messagesContractModel(t, st, a)); !slices.Equal(got, []string{"sentinel-a", "sentinel-a-2"}) {
		t.Errorf("the first session reads %q", got)
	}
	if got := rowsTexts(messagesContractModel(t, st, b)); !slices.Equal(got, []string{"sentinel-b"}) {
		t.Errorf("the second session reads %q", got)
	}
	if turnRewinds(t, st, a) != 0 || turnRewinds(t, st, b) != 0 {
		t.Error("the refused deactivation counted a rewind")
	}
	if err := st.Replace(ctx, b, sessions.ReplaceAll, false, []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "b-replaced")}); err != nil {
		t.Fatal(err)
	}
	if got := rowsTexts(messagesContractModel(t, st, a)); !slices.Equal(got, []string{"sentinel-a", "sentinel-a-2"}) {
		t.Errorf("after the other session's replacement the first session reads %q", got)
	}
	if got := rowsTexts(messagesContractModel(t, st, b)); !slices.Equal(got, []string{"b-replaced"}) {
		t.Errorf("the replaced session reads %q", got)
	}
	if messages, _ := rowsCounts(t, st, b); messages != 1 {
		t.Errorf("the replaced session counts %d messages, want 1", messages)
	}
}
