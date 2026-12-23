package sessions

import (
	"database/sql"
	"errors"
	"math"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// messagesContractSame verifies all stored message rows remain identical to before.
func messagesContractSame(t *testing.T, st *store, id string, before []*sessionsv1.Message, what string) {
	t.Helper()
	after := rowsAll(t, st, id)
	if len(after) != len(before) {
		t.Fatalf("%s left rows %v, want %v", what, rowIDList(after), rowIDList(before))
	}
	for i := range before {
		if !proto.Equal(after[i], before[i]) {
			t.Errorf("%s modified row %d from %v to %v", what, before[i].GetId(), before[i], after[i])
		}
	}
}

// messagesContractStates returns formatted "text:visibility" entries for all rows in ID order.
func messagesContractStates(t *testing.T, st *store, id string) []string {
	t.Helper()
	var out []string
	for _, m := range rowsAll(t, st, id) {
		state := "active"
		switch {
		case m.GetCompacted():
			state = "folded"
		case m.GetRemoved():
			state = "rewound"
		}
		out = append(out, m.GetText()+":"+state)
	}
	return out
}

// messagesContractCompact runs compactTx across all active rows under optional lock holder.
func messagesContractCompact(t *testing.T, st *store, id, holder, text string) error {
	t.Helper()
	return st.write(t.Context(), func(tx *sql.Tx) error {
		return st.compactTx(t.Context(), tx, compaction{session: id, through: math.MaxInt64, holder: holder,
			messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text}}})
	})
}

// Compact populates IDs and ownership versions on inserted messages so subsequent AppendBatch repairs match them
// (upstream test_compact_hands_out_ownership_versions_a_later_edit_rewrites_with).
func TestCompactHandsOutTheVersionALaterEditRewritesWith(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	first := plainMessage(sessionsv1.Role_ROLE_USER, "m0")
	st, id := pruneOwned(t, first)
	partial := plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "partial")
	if err := st.Compact(ctx, id, first.GetId(), revisionOf(t, st, id), []*sessionsv1.Message{partial}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if partial.GetId() <= 0 || partial.GetVersion() == "" {
		t.Fatalf("Compact returned id=%d version=%q", partial.GetId(), partial.GetVersion())
	}
	outcomes, err := st.AppendBatch(ctx, id, 0, []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "completed answer",
		Id: partial.GetId(), Version: partial.GetVersion()}})
	if err != nil || len(outcomes) != 1 || outcomes[0].Disposition != sessions.BatchRepaired || outcomes[0].ID != partial.GetId() {
		t.Fatalf("repair AppendBatch returned %v, %v", outcomes, err)
	}
	if got := rowsTexts(messagesContractModel(t, st, id)); !slices.Equal(got, []string{"completed answer"}) {
		t.Errorf("model messages = %q", got)
	}
}

// Compact preserves sub-microsecond timestamps and deduplicates display rows by UID
// (upstream test_compact_stores_the_exact_epoch_timestamp_a_replacement_row_carries).
func TestCompactKeepsTheExactTimeOfACopy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const exact = 1791234649.8550882
	turn := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "one logical turn", Time: timestamppb.New(fromSeconds(exact))}
	st, id := pruneOwned(t, turn)
	copied := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "one logical turn", Uid: turn.GetUid(), Time: turn.GetTime()}
	if err := st.Compact(ctx, id, turn.GetId(), revisionOf(t, st, id), []*sessionsv1.Message{copied}, nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, row := range []int64{turn.GetId(), copied.GetId()} {
		var stored float64
		if err := st.readRetrying(ctx, func(db *sql.DB) error {
			return db.QueryRowContext(ctx, `SELECT timestamp FROM messages WHERE id = ?`, row).Scan(&stored)
		}); err != nil {
			t.Fatal(err)
		}
		if stored != exact {
			t.Errorf("row %d timestamp = %.7f, want %.7f", row, stored, exact)
		}
	}
	shown := shownMessages(t, st, id)
	if len(shown) != 1 || !shown[0].GetTime().AsTime().Equal(turn.GetTime().AsTime()) {
		t.Errorf("displayed messages = %v, want single row at %v", shown, turn.GetTime().AsTime())
	}
}

// Compact rolls back atomically if any replacement message fails validation
// (upstream test_a_compaction_with_a_row_that_cannot_be_stored_changes_nothing).
func TestCompactWithAMessageThatCannotBeStoredChangesNothing(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	reply := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "old-assistant", ToolCalls: messagesContractCalls(1, "old")}
	st, id := pruneOwned(t, plainMessage(sessionsv1.Role_ROLE_USER, "old-user"), reply)
	before := rowsAll(t, st, id)
	err := st.Compact(ctx, id, reply.GetId(), revisionOf(t, st, id), []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "summary"),
		{Role: sessionsv1.Role_ROLE_USER, Merged: -1}}, nil, nil)
	if err == nil {
		t.Fatal("invalid compaction unexpectedly succeeded")
	}
	messagesContractSame(t, st, id, before, "failed compaction")
	if messages, calls := rowsCounts(t, st, id); messages != 2 || calls != 1 {
		t.Errorf("counts = %d messages and %d tool calls, want 2 and 1", messages, calls)
	}
}

// Compact folds summarized rows in model view, preserves them in display view before the summary,
// and updates session counts (upstream test_compact_archives_active_rows_and_inserts_replacement).
func TestCompactFoldsTheActiveRows(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	seeded := []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "m0"), plainMessage(sessionsv1.Role_ROLE_USER, "m1"),
		plainMessage(sessionsv1.Role_ROLE_USER, "m2")}
	st, id := pruneOwned(t, seeded...)
	summary := plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "SUMMARY")
	if err := st.Compact(ctx, id, seeded[2].GetId(), revisionOf(t, st, id), []*sessionsv1.Message{summary}, nil, nil); err != nil {
		t.Fatal(err)
	}
	model := messagesContractModel(t, st, id)
	if len(model) != 1 || model[0].GetRole() != sessionsv1.Role_ROLE_ASSISTANT || model[0].GetText() != "SUMMARY" {
		t.Fatalf("model messages = %v, want SUMMARY", model)
	}
	if got := messagesContractStates(t, st, id); !slices.Equal(got, []string{"m0:folded", "m1:folded", "m2:folded", "SUMMARY:active"}) {
		t.Errorf("row states = %q", got)
	}
	shown := shownMessages(t, st, id)
	if got := rowsTexts(shown); !slices.Equal(got, []string{"m0", "m1", "m2", "SUMMARY"}) || !shown[0].GetCompacted() || shown[3].GetCompacted() {
		t.Errorf("displayed messages = %q", got)
	}
	if messages, calls := rowsCounts(t, st, id); messages != 1 || calls != 0 {
		t.Errorf("counts = %d messages and %d tool calls, want 1 and 0", messages, calls)
	}
}

// Session totals after Compact reflect only active replacement rows, excluding folded rows
// (upstream test_compact_totals_recomputed_from_replacement_set).
func TestCompactCountsTheMessagesItStored(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	first := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "m0", ToolCalls: messagesContractCalls(3, "pre")}
	st, id := pruneOwned(t, first)
	if err := st.Compact(ctx, id, first.GetId(), revisionOf(t, st, id), []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "SUMMARY"),
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "calls", ToolCalls: messagesContractCalls(1, "post")},
		{Role: sessionsv1.Role_ROLE_TOOL, Text: "out", ToolName: "terminal", ToolCallId: "call-post-0"}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if messages, calls := rowsCounts(t, st, id); messages != 3 || calls != 1 {
		t.Errorf("counts = %d messages and %d tool calls, want 3 and 1", messages, calls)
	}
}

// Messages appended after the watermark are cloned after the summary in model view while their originals are marked removed;
// display order places messages at their initial storage slot before the summary
// (upstream test_compact_watermark_preserves_concurrent_tail_as_fresh_rows).
func TestCompactMovesTheRowsPastTheWatermark(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id := pruneOwned(t, plainMessage(sessionsv1.Role_ROLE_USER, "m0"), plainMessage(sessionsv1.Role_ROLE_USER, "m1"),
		plainMessage(sessionsv1.Role_ROLE_USER, "m2"))
	watermark, err := st.Watermark(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	tailA, tailB := plainMessage(sessionsv1.Role_ROLE_USER, "tail-a"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "tail-b")
	if err := st.Append(ctx, id, tailA, tailB); err != nil {
		t.Fatal(err)
	}
	if err := st.Compact(ctx, id, watermark, revisionOf(t, st, id), []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "SUMMARY")}, nil,
		nil); err != nil {
		t.Fatal(err)
	}
	model := messagesContractModel(t, st, id)
	if got := rowsTexts(model); !slices.Equal(got, []string{"SUMMARY", "tail-a", "tail-b"}) {
		t.Fatalf("model messages = %q", got)
	}
	if ids := rowIDList(model); slices.Contains(ids, tailA.GetId()) || slices.Contains(ids, tailB.GetId()) {
		t.Errorf("model view retained original tail IDs: %v", ids)
	}
	if got := messagesContractStates(t, st, id); !slices.Equal(got, []string{"m0:folded", "m1:folded", "m2:folded", "tail-a:rewound",
		"tail-b:rewound", "SUMMARY:active", "tail-a:active", "tail-b:active"}) {
		t.Errorf("row states = %q", got)
	}
	if got := rowsTexts(shownMessages(t, st, id)); !slices.Equal(got, []string{"m0", "m1", "m2", "tail-a", "tail-b", "SUMMARY"}) {
		t.Errorf("displayed messages = %q", got)
	}
}

// Tail messages carried verbatim supersede their originals (marking originals removed so display shows each message once)
// (upstream test_compact_carried_tail_originals_get_rewind_visibility).
func TestCompactTakesTheRowOfAKeptTailOutOfView(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	seeded := []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "m0"), plainMessage(sessionsv1.Role_ROLE_USER, "m1"),
		plainMessage(sessionsv1.Role_ROLE_USER, "m2"), plainMessage(sessionsv1.Role_ROLE_USER, "m3")}
	st, id := pruneOwned(t, seeded...)
	kept := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "m3", Uid: seeded[3].GetUid()}
	if err := st.write(ctx, func(tx *sql.Tx) error {
		return st.compactTx(ctx, tx, compaction{session: id, through: math.MaxInt64, tail: 1,
			messages: []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "SUMMARY"), kept}})
	}); err != nil {
		t.Fatal(err)
	}
	if got := messagesContractStates(t, st, id); !slices.Equal(got, []string{"m0:folded", "m1:folded", "m2:folded", "m3:rewound",
		"SUMMARY:active", "m3:active"}) {
		t.Errorf("row states = %q", got)
	}
	shown := shownMessages(t, st, id)
	if got := rowsTexts(shown); !slices.Equal(got, []string{"m0", "m1", "m2", "m3", "SUMMARY"}) || shown[3].GetId() != kept.GetId() {
		t.Errorf("displayed = %q ids=%v, want m3 once at copy %d", got, rowIDList(shown), kept.GetId())
	}
	if messages, _ := rowsCounts(t, st, id); messages != 2 {
		t.Errorf("message count = %d, want 2", messages)
	}
}

// A watermark of 0 on an empty transcript preserves all rows inserted afterward after the summary
// (upstream test_watermark_captured_on_empty_transcript_preserves_everything_after).
func TestCompactFromAnEmptyWatermarkKeepsEveryLaterRow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id := pruneOwned(t)
	watermark, err := st.Watermark(ctx, id)
	if err != nil || watermark != 0 {
		t.Fatalf("empty transcript watermark = %d (%v)", watermark, err)
	}
	if err := st.Append(ctx, id, plainMessage(sessionsv1.Role_ROLE_USER, "appeared later")); err != nil {
		t.Fatal(err)
	}
	if err := st.Compact(ctx, id, watermark, revisionOf(t, st, id), []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "SUMMARY")}, nil,
		nil); err != nil {
		t.Fatal(err)
	}
	if got := rowsTexts(messagesContractModel(t, st, id)); !slices.Equal(got, []string{"SUMMARY", "appeared later"}) {
		t.Errorf("model messages = %q", got)
	}
}

// Held-lock compactions fail with ErrCompressionInProgress on expired or cross-session locks and succeed when reacquired;
// unlocked compactions run unfenced (upstream test_compact_with_expired_lease_token_refuses_without_publishing and
// test_compact_token_for_foreign_resource_refuses).
func TestCompactUnderASummaryLockNeedsTheLiveLockOfTheSession(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id := pruneOwned(t, plainMessage(sessionsv1.Role_ROLE_USER, "user turn 0"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "assistant turn 0"))
	locks := st.Coordination()
	before := rowsAll(t, st, id)
	if won, err := locks.TryCompressionLock(ctx, id, "owner", time.Minute); err != nil || !won {
		t.Fatalf("TryCompressionLock returned %v, %v", won, err)
	}
	rowsExec(t, st, `UPDATE compression_locks SET expires_at = 1 WHERE session_id = ?`, id)
	if err := messagesContractCompact(t, st, id, "owner", "stale"); !errors.Is(err, fault.ErrCompressionInProgress) {
		t.Fatalf("expired-lock compact returned %v", err)
	}
	messagesContractSame(t, st, id, before, "expired-lock compact")
	if won, err := locks.TryCompressionLock(ctx, id, "owner", time.Minute); err != nil || !won {
		t.Fatalf("reacquired TryCompressionLock returned %v, %v", won, err)
	}
	if err := messagesContractCompact(t, st, id, "owner", "SUMMARY"); err != nil {
		t.Fatalf("reacquired compact returned %v", err)
	}
	if got := rowsTexts(messagesContractModel(t, st, id)); !slices.Equal(got, []string{"SUMMARY"}) {
		t.Errorf("model messages = %q", got)
	}

	other := ownedTestSession(t, st)
	if err := st.Append(ctx, other, plainMessage(sessionsv1.Role_ROLE_USER, "user turn 0")); err != nil {
		t.Fatal(err)
	}
	elsewhere := ownedTestSession(t, st)
	if won, err := locks.TryCompressionLock(ctx, elsewhere, "owner", time.Minute); err != nil || !won {
		t.Fatalf("foreign TryCompressionLock returned %v, %v", won, err)
	}
	before = rowsAll(t, st, other)
	if err := messagesContractCompact(t, st, other, "owner", "stale"); !errors.Is(err, fault.ErrCompressionInProgress) {
		t.Fatalf("foreign-lock compact returned %v", err)
	}
	messagesContractSame(t, st, other, before, "foreign-lock compact")
	if err := messagesContractCompact(t, st, other, "", "SUMMARY"); err != nil {
		t.Fatalf("unlocked compact returned %v", err)
	}
	if got := rowsTexts(messagesContractModel(t, st, other)); !slices.Equal(got, []string{"SUMMARY"}) {
		t.Errorf("other session model messages = %q", got)
	}
}
