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

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// messagesContractSame fails the test unless the session holds the rows it held before, each one as it was
func messagesContractSame(t *testing.T, st *store, id string, before []*sessionsv1.Message, what string) {
	t.Helper()
	after := rowsAll(t, st, id)
	if len(after) != len(before) {
		t.Fatalf("%s left the rows %v, want %v", what, rowIDList(after), rowIDList(before))
	}
	for i := range before {
		if !proto.Equal(after[i], before[i]) {
			t.Errorf("%s changed row %d from %v to %v", what, before[i].GetId(), before[i], after[i])
		}
	}
}

// messagesContractStates returns, for each row of every visibility in id order, its text and whether it is folded or rewound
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

// messagesContractCompact runs an in-place compaction of every active row under the summary lock of holder, empty for none, in a write of
// its own
func messagesContractCompact(t *testing.T, st *store, id, holder, text string) error {
	t.Helper()
	return st.write(t.Context(), func(tx *sql.Tx) error {
		return st.compactTx(t.Context(), tx, compaction{session: id, through: math.MaxInt64, holder: holder,
			messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text}}})
	})
}

// A compaction gives every message it stores the version of its row, and a batch message that names the row with that version rewrites
// it in place, so an edit of a message a compaction stored is saved (upstream
// test_compact_hands_out_ownership_versions_a_later_edit_rewrites_with)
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
		t.Fatalf("the compaction gave the message the id %d and the version %q", partial.GetId(), partial.GetVersion())
	}
	outcomes, err := st.AppendBatch(ctx, id, 0, []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "completed answer",
		Id: partial.GetId(), Version: partial.GetVersion()}})
	if err != nil || len(outcomes) != 1 || outcomes[0].Disposition != sessions.BatchRepaired || outcomes[0].ID != partial.GetId() {
		t.Fatalf("the edit answered %v, %v", outcomes, err)
	}
	if got := rowsTexts(messagesContractModel(t, st, id)); !slices.Equal(got, []string{"completed answer"}) {
		t.Errorf("after the edit the model reads %q", got)
	}
}

// A row's time is stored exactly, also with a fraction of a second finer than a microsecond, so the copy a compaction stores of a message
// keeps the time of the message's row, and the display shows the message once (upstream
// test_compact_stores_the_exact_epoch_timestamp_a_replacement_row_carries)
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
			t.Errorf("row %d stores the time %.7f, want %.7f", row, stored, exact)
		}
	}
	shown := shownMessages(t, st, id)
	if len(shown) != 1 || !shown[0].GetTime().AsTime().Equal(turn.GetTime().AsTime()) {
		t.Errorf("the display shows %v, want the turn once at %v", shown, turn.GetTime().AsTime())
	}
}

// A compaction with a message the store can't store fails whole: the rows, their states and the counts stay as they were (upstream
// test_a_compaction_with_a_row_that_cannot_be_stored_changes_nothing)
func TestCompactWithAMessageThatCannotBeStoredChangesNothing(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	reply := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "old-assistant", ToolCalls: messagesContractCalls(1, "old")}
	st, id := pruneOwned(t, plainMessage(sessionsv1.Role_ROLE_USER, "old-user"), reply)
	before := rowsAll(t, st, id)
	err := st.Compact(ctx, id, reply.GetId(), revisionOf(t, st, id), []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "summary"),
		{Role: sessionsv1.Role_ROLE_USER, Merged: -1}}, nil, nil)
	if err == nil {
		t.Fatal("a compaction with a message that can't be stored was stored")
	}
	messagesContractSame(t, st, id, before, "the failed compaction")
	if messages, calls := rowsCounts(t, st, id); messages != 2 || calls != 1 {
		t.Errorf("after the failed compaction the session counts %d messages and %d tool calls, want 2 and 1", messages, calls)
	}
}

// A compaction folds the active rows: the model reads the summary alone, every row stays stored, the folded rows show before the summary,
// and the counts are those of the summary (upstream test_compact_archives_active_rows_and_inserts_replacement)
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
		t.Fatalf("the model reads %v, want the summary alone", model)
	}
	if got := messagesContractStates(t, st, id); !slices.Equal(got, []string{"m0:folded", "m1:folded", "m2:folded", "SUMMARY:active"}) {
		t.Errorf("the session stores %q", got)
	}
	shown := shownMessages(t, st, id)
	if got := rowsTexts(shown); !slices.Equal(got, []string{"m0", "m1", "m2", "SUMMARY"}) || !shown[0].GetCompacted() || shown[3].GetCompacted() {
		t.Errorf("the display shows %q", got)
	}
	if messages, calls := rowsCounts(t, st, id); messages != 1 || calls != 0 {
		t.Errorf("the session counts %d messages and %d tool calls, want 1 and 0", messages, calls)
	}
}

// The counts after a compaction are those of the messages it stored, the tool calls of the folded rows left out (upstream
// test_compact_totals_recomputed_from_replacement_set)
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
		t.Errorf("the session counts %d messages and %d tool calls, want 3 and 1", messages, calls)
	}
}

// The rows stored after the watermark the summary read move behind the compaction as new rows, their originals leave the transcript and
// the rows the summary read fold. By ruling 3.31a a message shows at the place where the session first stored it, so the moved messages
// keep their place before the summary in the display, where upstream shows them after it (upstream
// test_compact_watermark_preserves_concurrent_tail_as_fresh_rows)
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
		t.Fatalf("the model reads %q", got)
	}
	if ids := rowIDList(model); slices.Contains(ids, tailA.GetId()) || slices.Contains(ids, tailB.GetId()) {
		t.Errorf("the model reads the original rows of the tail: %v", ids)
	}
	if got := messagesContractStates(t, st, id); !slices.Equal(got, []string{"m0:folded", "m1:folded", "m2:folded", "tail-a:rewound",
		"tail-b:rewound", "SUMMARY:active", "tail-a:active", "tail-b:active"}) {
		t.Errorf("the session stores %q", got)
	}
	if got := rowsTexts(shownMessages(t, st, id)); !slices.Equal(got, []string{"m0", "m1", "m2", "tail-a", "tail-b", "SUMMARY"}) {
		t.Errorf("the display shows %q", got)
	}
}

// A copy of the kept tail among the messages a compaction stores stands for its stored row, which leaves the transcript instead of
// folding, so the message shows once: the copy, at the place of the row (ruling 3.31a; upstream
// test_compact_carried_tail_originals_get_rewind_visibility)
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
		t.Errorf("the session stores %q", got)
	}
	shown := shownMessages(t, st, id)
	if got := rowsTexts(shown); !slices.Equal(got, []string{"m0", "m1", "m2", "m3", "SUMMARY"}) || shown[3].GetId() != kept.GetId() {
		t.Errorf("the display shows %q with the rows %v, want m3 once as its copy %d", got, rowIDList(shown), kept.GetId())
	}
	if messages, _ := rowsCounts(t, st, id); messages != 2 {
		t.Errorf("the session counts %d messages, want 2", messages)
	}
}

// A watermark read from an empty transcript is 0, and every row stored after it follows the summary (upstream
// test_watermark_captured_on_empty_transcript_preserves_everything_after)
func TestCompactFromAnEmptyWatermarkKeepsEveryLaterRow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id := pruneOwned(t)
	watermark, err := st.Watermark(ctx, id)
	if err != nil || watermark != 0 {
		t.Fatalf("the watermark of an empty transcript is %d (%v)", watermark, err)
	}
	if err := st.Append(ctx, id, plainMessage(sessionsv1.Role_ROLE_USER, "appeared later")); err != nil {
		t.Fatal(err)
	}
	if err := st.Compact(ctx, id, watermark, revisionOf(t, st, id), []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "SUMMARY")}, nil,
		nil); err != nil {
		t.Fatal(err)
	}
	if got := rowsTexts(messagesContractModel(t, st, id)); !slices.Equal(got, []string{"SUMMARY", "appeared later"}) {
		t.Errorf("the model reads %q", got)
	}
}

// A compaction under a summary lock commits only while its holder has the live lock of the session: a lock whose time ran out refuses
// it, and the same holder commits once it takes the lock again. A lock the holder has on another session does not stand for this one,
// and a compaction without a lock is not fenced (upstream test_compact_with_expired_lease_token_refuses_without_publishing and
// test_compact_token_for_foreign_resource_refuses)
func TestCompactUnderASummaryLockNeedsTheLiveLockOfTheSession(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id := pruneOwned(t, plainMessage(sessionsv1.Role_ROLE_USER, "user turn 0"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "assistant turn 0"))
	locks := st.Coordination()
	before := rowsAll(t, st, id)
	if won, err := locks.TryCompressionLock(ctx, id, "owner", time.Minute); err != nil || !won {
		t.Fatalf("the summary lock was not taken: %v", err)
	}
	rowsExec(t, st, `UPDATE compression_locks SET expires_at = 1 WHERE session_id = ?`, id)
	if err := messagesContractCompact(t, st, id, "owner", "stale"); !errors.Is(err, fault.ErrCompressionInProgress) {
		t.Fatalf("a compaction under a lock whose time ran out answered %v", err)
	}
	messagesContractSame(t, st, id, before, "the compaction under a lock whose time ran out")
	if won, err := locks.TryCompressionLock(ctx, id, "owner", time.Minute); err != nil || !won {
		t.Fatalf("the summary lock was not taken again: %v", err)
	}
	if err := messagesContractCompact(t, st, id, "owner", "SUMMARY"); err != nil {
		t.Fatalf("a compaction under the lock taken again answered %v", err)
	}
	if got := rowsTexts(messagesContractModel(t, st, id)); !slices.Equal(got, []string{"SUMMARY"}) {
		t.Errorf("the model reads %q", got)
	}

	other := ownedTestSession(t, st)
	if err := st.Append(ctx, other, plainMessage(sessionsv1.Role_ROLE_USER, "user turn 0")); err != nil {
		t.Fatal(err)
	}
	elsewhere := ownedTestSession(t, st)
	if won, err := locks.TryCompressionLock(ctx, elsewhere, "owner", time.Minute); err != nil || !won {
		t.Fatalf("the summary lock of the other session was not taken: %v", err)
	}
	before = rowsAll(t, st, other)
	if err := messagesContractCompact(t, st, other, "owner", "stale"); !errors.Is(err, fault.ErrCompressionInProgress) {
		t.Fatalf("a compaction under the lock of another session answered %v", err)
	}
	messagesContractSame(t, st, other, before, "the compaction under the lock of another session")
	if err := messagesContractCompact(t, st, other, "", "SUMMARY"); err != nil {
		t.Fatalf("a compaction without a lock answered %v", err)
	}
	if got := rowsTexts(messagesContractModel(t, st, other)); !slices.Equal(got, []string{"SUMMARY"}) {
		t.Errorf("the model of the other session reads %q", got)
	}
}
