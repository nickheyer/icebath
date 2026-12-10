package sessions

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// messagesContractAt returns the time of second s of the morning the upstream messages contract stamps its rows with
func messagesContractAt(s int) time.Time {
	return time.Date(2026, 9, 11, 10, 0, s, 0, time.UTC)
}

// messagesContractCalls returns n tool calls named after the tag, as the upstream messages contract builds them
func messagesContractCalls(n int, tag string) []*sessionsv1.ToolCall {
	out := make([]*sessionsv1.ToolCall, n)
	for i := range out {
		out[i] = &sessionsv1.ToolCall{Id: fmt.Sprintf("call-%s-%d", tag, i), Name: "terminal", Arguments: "{}"}
	}
	return out
}

// messagesContractModel reads the rows the model reads
func messagesContractModel(t *testing.T, st *store, id string) []*sessionsv1.Message {
	t.Helper()
	list, err := st.Messages(t.Context(), id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// Each append gives its message a new id, and the rows read back in the order they were stored, each with the time it was given, times
// out of order included (upstream test_append_returns_distinct_ids_identifying_rows_in_insertion_order and
// test_readback_is_insertion_order_with_timestamps_stored_as_given)
func TestAppendKeepsInsertOrderAndTheGivenTimes(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t)
	seconds := []int{50, 10, 30, 20}
	var given []*sessionsv1.Message
	for i, s := range seconds {
		m := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: fmt.Sprintf("ordered-%d", i), Time: timestamppb.New(messagesContractAt(s))}
		if i%2 == 1 {
			m.Role = sessionsv1.Role_ROLE_ASSISTANT
		}
		if err := st.Append(t.Context(), id, m); err != nil {
			t.Fatal(err)
		}
		given = append(given, m)
	}
	ids := rowIDList(given)
	if !slices.IsSorted(ids) || len(slices.Compact(slices.Clone(ids))) != len(ids) || ids[0] <= 0 {
		t.Fatalf("the appends gave the ids %v, want distinct ids in the order of the appends", ids)
	}
	stored := messagesContractModel(t, st, id)
	if got := rowIDList(stored); !slices.Equal(got, ids) {
		t.Fatalf("the rows read back as %v, want %v", got, ids)
	}
	for i, m := range stored {
		if m.GetText() != fmt.Sprintf("ordered-%d", i) || !m.GetTime().AsTime().Equal(messagesContractAt(seconds[i])) {
			t.Errorf("row %d reads %q at %v, want ordered-%d at %v", i, m.GetText(), m.GetTime().AsTime(), i, messagesContractAt(seconds[i]))
		}
	}
}

// A stored row reads back with the role, text, tool calls, tool name and call id it was written with, active, and with nothing it was not
// written with (upstream test_append_field_round_trip)
func TestAppendRoundTripsTheFields(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t)
	calls := messagesContractCalls(2, "rt")
	reply := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "calling tools", ToolCalls: calls, Time: timestamppb.New(messagesContractAt(0))}
	result := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "tool output", ToolName: "terminal", ToolCallId: "call-rt-0",
		Time: timestamppb.New(messagesContractAt(1))}
	if err := st.Append(t.Context(), id, reply, result); err != nil {
		t.Fatal(err)
	}
	stored := messagesContractModel(t, st, id)
	if len(stored) != 2 {
		t.Fatalf("the session stores %d rows, want 2", len(stored))
	}
	assistant, tool := stored[0], stored[1]
	if assistant.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || assistant.GetText() != "calling tools" || len(assistant.GetToolCalls()) != 2 {
		t.Fatalf("the reply reads %v", assistant)
	}
	for i, call := range assistant.GetToolCalls() {
		if call.GetId() != calls[i].GetId() || call.GetName() != "terminal" || call.GetArguments() != "{}" {
			t.Errorf("call %d reads %v, want %v", i, call, calls[i])
		}
	}
	if tool.GetRole() != sessionsv1.Role_ROLE_TOOL || tool.GetToolName() != "terminal" || tool.GetToolCallId() != "call-rt-0" || tool.GetText() != "tool output" {
		t.Errorf("the result reads %v", tool)
	}
	if assistant.GetRemoved() || assistant.GetCompacted() || tool.GetRemoved() || tool.GetCompacted() {
		t.Error("a row just stored is not active")
	}
	if assistant.GetToolName() != "" || assistant.GetToolCallId() != "" || len(tool.GetToolCalls()) != 0 {
		t.Errorf("the reply reads the tool %q and call %q, the result %d calls", assistant.GetToolName(), assistant.GetToolCallId(), len(tool.GetToolCalls()))
	}
}

// The store keeps its own copy of what a write took: changing the text or a tool call of a message after Append or AppendBatch stored it
// leaves the stored row as written (upstream test_changing_a_written_message_afterwards_changes_nothing_stored, the append and batch arms)
func TestAppendKeepsItsOwnCopyOfTheMessage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	for _, batch := range []bool{false, true} {
		st, id := pruneOwned(t)
		m := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "as written", ToolCalls: messagesContractCalls(1, "n")}
		if batch {
			if _, err := st.AppendBatch(ctx, id, 0, []*sessionsv1.Message{m}); err != nil {
				t.Fatal(err)
			}
		} else if err := st.Append(ctx, id, m); err != nil {
			t.Fatal(err)
		}
		m.Text, m.ToolCalls[0].Name, m.ToolCalls[0].Arguments = "changed", "changed", `{"changed":true}`
		stored := messagesContractModel(t, st, id)
		if len(stored) != 1 || stored[0].GetText() != "as written" || stored[0].GetToolCalls()[0].GetName() != "terminal" ||
			stored[0].GetToolCalls()[0].GetArguments() != "{}" {
			t.Errorf("with batch %v a change after the write reads back as %v", batch, stored)
		}
	}
}

// The session counts every row an append stores and every tool call those rows make (upstream test_totals_count_rows_and_tool_call_entries)
func TestAppendCountsRowsAndToolCalls(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t)
	if err := st.Append(t.Context(), id,
		plainMessage(sessionsv1.Role_ROLE_USER, "plain 1"),
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "two calls", ToolCalls: messagesContractCalls(2, "m1")},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "out", ToolName: "terminal", ToolCallId: "call-m1-0"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "three calls", ToolCalls: messagesContractCalls(3, "m2")},
		plainMessage(sessionsv1.Role_ROLE_USER, "plain 2"),
	); err != nil {
		t.Fatal(err)
	}
	if messages, calls := rowsCounts(t, st, id); messages != 5 || calls != 5 {
		t.Errorf("the session counts %d messages and %d tool calls, want 5 and 5", messages, calls)
	}
}

// A batch lands after the rows stored before it, in the order of the batch, with its tool calls, and adds its rows and calls to the
// counts. An empty batch stores and counts nothing (upstream test_batch_lands_after_prior_rows_in_batch_order_and_bumps_totals and
// test_empty_batch_is_a_no_op)
func TestAppendBatchLandsAfterThePriorRows(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id := pruneOwned(t, plainMessage(sessionsv1.Role_ROLE_USER, "pre-batch"))
	calls := messagesContractCalls(2, "b")
	batch := []*sessionsv1.Message{
		plainMessage(sessionsv1.Role_ROLE_USER, "b-0"),
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "b-1", ToolCalls: calls},
		{Role: sessionsv1.Role_ROLE_TOOL, Text: "b-2", ToolName: "terminal", ToolCallId: "call-b-0"},
	}
	outcomes, err := st.AppendBatch(ctx, id, 0, batch)
	if err != nil || len(outcomes) != 3 {
		t.Fatalf("the batch answered %v, %v", outcomes, err)
	}
	for i, o := range outcomes {
		if o.Disposition != sessions.BatchAppended {
			t.Errorf("message %d of the batch answered %+v, want it stored", i, o)
		}
	}
	stored := messagesContractModel(t, st, id)
	if got := rowsTexts(stored); !slices.Equal(got, []string{"pre-batch", "b-0", "b-1", "b-2"}) {
		t.Fatalf("the session reads %q", got)
	}
	if got := stored[2].GetToolCalls(); len(got) != 2 || got[0].GetId() != "call-b-0" || got[1].GetId() != "call-b-1" {
		t.Errorf("the reply of the batch reads the calls %v", got)
	}
	if messages, calls := rowsCounts(t, st, id); messages != 4 || calls != 2 {
		t.Errorf("the session counts %d messages and %d tool calls, want 4 and 2", messages, calls)
	}
	if outcomes, err := st.AppendBatch(ctx, id, 0, nil); err != nil || len(outcomes) != 0 {
		t.Fatalf("an empty batch answered %v, %v", outcomes, err)
	}
	if got := rowsTexts(messagesContractModel(t, st, id)); len(got) != 4 {
		t.Errorf("after an empty batch the session reads %q", got)
	}
	if messages, calls := rowsCounts(t, st, id); messages != 4 || calls != 2 {
		t.Errorf("after an empty batch the session counts %d messages and %d tool calls, want 4 and 2", messages, calls)
	}
}

// A batch message that names its row with the row's version rewrites the row in place and stores nothing new. Icebath counts the session
// again whenever such a repair changes how many tool calls the row makes, so the counts always match the active rows; upstream's counts
// catch up at the next replacement, which leaves them where Icebath's already are (upstream
// test_owned_repair_leaves_totals_until_a_recounting_write)
func TestAppendBatchRepairCountsTheRowsAgain(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id := pruneOwned(t)
	first, err := st.AppendBatch(ctx, id, 0, []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "ask"),
		plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "draft")})
	if err != nil || len(first) != 2 {
		t.Fatalf("the batch answered %v, %v", first, err)
	}
	mine := first[1]
	repaired, err := st.AppendBatch(ctx, id, 0, []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "draft",
		ToolCalls: messagesContractCalls(1, "r"), Id: mine.ID, Version: mine.Version}})
	if err != nil || len(repaired) != 1 || repaired[0].Disposition != sessions.BatchRepaired || repaired[0].ID != mine.ID {
		t.Fatalf("the repair answered %v, %v", repaired, err)
	}
	stored := messagesContractModel(t, st, id)
	if got := rowIDList(stored); !slices.Equal(got, []int64{first[0].ID, mine.ID}) || len(stored[1].GetToolCalls()) != 1 {
		t.Fatalf("after the repair the session reads the rows %v with %d calls on the reply", got, len(stored[1].GetToolCalls()))
	}
	if messages, calls := rowsCounts(t, st, id); messages != 2 || calls != 1 {
		t.Errorf("after the repair the session counts %d messages and %d tool calls, want 2 and 1", messages, calls)
	}
	if err := st.Replace(ctx, id, sessions.ReplaceArchive, false, []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "ask"),
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "draft", ToolCalls: messagesContractCalls(1, "r")}}); err != nil {
		t.Fatal(err)
	}
	if got := rowsTexts(messagesContractModel(t, st, id)); !slices.Equal(got, []string{"ask", "draft"}) {
		t.Errorf("after the replacement the session reads %q", got)
	}
	if messages, calls := rowsCounts(t, st, id); messages != 2 || calls != 1 {
		t.Errorf("after the replacement the session counts %d messages and %d tool calls, want 2 and 1", messages, calls)
	}
}

// Appends from many goroutines at once all land: every append succeeds with an id of its own, and the counts and the rows are exactly what
// was appended (upstream test_concurrent_append_storm_exact_totals_and_distinct_ids)
func TestAppendStormStoresEveryMessageOnce(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t)
	const actors, rounds = 8, 20
	var mu sync.Mutex
	var ids []int64
	var failures []error
	var wg sync.WaitGroup
	for a := range actors {
		wg.Go(func() {
			for r := range rounds {
				m := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: fmt.Sprintf("storm-%d-%d", a, r),
					ToolCalls: messagesContractCalls(2, fmt.Sprintf("%d-%d", a, r))}
				err := st.Append(t.Context(), id, m)
				mu.Lock()
				if err != nil {
					failures = append(failures, err)
				} else {
					ids = append(ids, m.GetId())
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(failures) != 0 {
		t.Fatalf("the storm failed %d appends, the first with %v", len(failures), failures[0])
	}
	slices.Sort(ids)
	if len(ids) != actors*rounds || len(slices.Compact(slices.Clone(ids))) != actors*rounds {
		t.Fatalf("the storm stored %d messages with %d distinct ids, want %d", len(ids), len(slices.Compact(slices.Clone(ids))), actors*rounds)
	}
	if messages, calls := rowsCounts(t, st, id); messages != actors*rounds || calls != actors*rounds*2 {
		t.Errorf("the session counts %d messages and %d tool calls, want %d and %d", messages, calls, actors*rounds, actors*rounds*2)
	}
	var want []string
	for a := range actors {
		for r := range rounds {
			want = append(want, fmt.Sprintf("storm-%d-%d", a, r))
		}
	}
	got := rowsTexts(messagesContractModel(t, st, id))
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("the session reads %d rows that are not the %d appended", len(got), len(want))
	}
}

// A result stored without a call uid takes the uid of the call it answers, and one stored with a call uid keeps it, by a batch and by a
// single append alike; the replay gives each its stored uid. Upstream's single append drops a given uid and pairs the result instead,
// which Icebath does only for a result without one (upstream test_a_result_row_replays_its_resolved_tool_call_uid_last,
// test_a_result_row_replays_its_stored_tool_call_uid_with_its_identity and
// test_a_result_row_appended_alone_does_not_store_a_given_tool_call_uid, their uid values; the dict key order of their replay is the
// order of a Python dict, which the proto message has no counterpart of)
func TestAppendStoresTheCallUIDOfAResult(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	call := callMessage("c1", "{}")
	st, id := pruneOwned(t, call)
	paired := resultMessage("c1", "out")
	if err := st.Append(ctx, id, paired); err != nil {
		t.Fatal(err)
	}
	batched := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "out", ToolCallId: "c1", ToolName: "terminal", ToolCallUid: "tu-stored"}
	if _, err := st.AppendBatch(ctx, id, 0, []*sessionsv1.Message{batched}); err != nil {
		t.Fatal(err)
	}
	given := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "out", ToolCallId: "c1", ToolName: "terminal", ToolCallUid: "tu-given"}
	if err := st.Append(ctx, id, given); err != nil {
		t.Fatal(err)
	}
	replay, err := st.Conversation(ctx, id, sessions.Model, false)
	if err != nil || len(replay) != 4 {
		t.Fatalf("the replay reads %v, %v", replay, err)
	}
	uid := replay[0].GetToolCalls()[0].GetUid()
	if uid == "" || uid != call.GetToolCalls()[0].GetUid() {
		t.Fatalf("the call replays with the uid %q, want the stored %q", uid, call.GetToolCalls()[0].GetUid())
	}
	for i, want := range []string{uid, "tu-stored", "tu-given"} {
		if got := replay[i+1].GetToolCallUid(); got != want {
			t.Errorf("result %d replays with the call uid %q, want %q", i, got, want)
		}
	}
}

// A live summary lock another writer holds never fences an append or a batch: both land, and the lock stays with its holder (upstream
// test_an_append_is_not_fenced_by_a_live_compression_lock)
func TestAppendIsNotFencedByASummaryLock(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id := pruneOwned(t)
	if won, err := st.Coordination().TryCompressionLock(ctx, id, "compressor", time.Minute); err != nil || !won {
		t.Fatalf("the summary lock was not taken: %v", err)
	}
	if err := st.Append(ctx, id, plainMessage(sessionsv1.Role_ROLE_USER, "u")); err != nil {
		t.Fatalf("an append under another writer's summary lock answered %v", err)
	}
	if _, err := st.AppendBatch(ctx, id, 0, []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "a")}); err != nil {
		t.Fatalf("a batch under another writer's summary lock answered %v", err)
	}
	if got := rowsTexts(messagesContractModel(t, st, id)); !slices.Equal(got, []string{"u", "a"}) {
		t.Errorf("the session reads %q", got)
	}
	if holder, err := st.Coordination().CompressionLockHolder(ctx, id); err != nil || holder != "compressor" {
		t.Errorf("the summary lock is held by %q (%v), want the compressor", holder, err)
	}
}
