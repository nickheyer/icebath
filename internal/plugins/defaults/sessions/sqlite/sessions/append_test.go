package sessions

import (
	"errors"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/export"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// A batch stored in chunks answers one outcome per message in order. Every message has its uid and every tool call its uid before the
// first chunk is written, so a result pairs with its call across the boundary, and an empty batch writes nothing
func TestAppendBatchStoresChunksInOrder(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t)
	if got, err := st.AppendBatch(t.Context(), id, 1, nil); err != nil || got != nil {
		t.Fatalf("an empty batch answered %v, %v", got, err)
	}
	batch := pruneTurnMessages()
	outcomes, err := st.AppendBatch(t.Context(), id, 1, batch)
	if err != nil || len(outcomes) != len(batch) {
		t.Fatalf("the batch answered %v, %v", outcomes, err)
	}
	for i, got := range outcomes {
		if got.Disposition != sessions.BatchAppended || got.ID != batch[i].GetId() || got.Version == "" || got.Version != batch[i].GetVersion() ||
			i > 0 && got.ID <= outcomes[i-1].ID || batch[i].GetUid() == "" {
			t.Fatalf("message %d answered %+v", i, got)
		}
	}
	call := batch[1].GetToolCalls()[0].GetUid()
	if call == "" || batch[2].GetToolCallUid() != call {
		t.Fatalf("the result answers the call uid %q, want %q", batch[2].GetToolCallUid(), call)
	}
	stored := pruneRows(t, st, id, sessions.Model)
	if len(stored) != 3 || stored[2].GetToolCallUid() != call || stored[1].GetToolCalls()[0].GetUid() != call {
		t.Fatalf("the stored turn is %v", stored)
	}
	if n := readCount(t, st, `SELECT message_count FROM sessions WHERE id = ?`, id); n != 3 {
		t.Errorf("the session counts %d messages, want 3", n)
	}
	if n := readCount(t, st, `SELECT tool_call_count FROM sessions WHERE id = ?`, id); n != 1 {
		t.Errorf("the session counts %d tool calls, want 1", n)
	}
}

// insert keeps a time given inside the trust window as it is, an early one included, and stores a time outside it as the time of the
// write, the way a message given no time is stored. Reasoning stays on assistant messages: the store's own Append keeps it on every role,
// while a batch keeps it on assistant messages alone and takes it off the other messages it stores, whose versions are those of their rows
func TestInsertKeepsTrustedTimesAndAssistantReasoning(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t)
	ctx := t.Context()
	early := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "early", Time: timestamppb.New(time.Unix(100, 0))}
	before := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "before 1970", Time: timestamppb.New(time.Unix(-5, 0))}
	after := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "past the window", Time: timestamppb.New(time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC))}
	from := time.Now()
	if err := st.Append(ctx, id, early, before, after); err != nil {
		t.Fatal(err)
	}
	to := time.Now()
	stored := pruneRows(t, st, id, sessions.All)
	if len(stored) != 3 || stored[0].GetTime() == nil || !stored[0].GetTime().AsTime().Equal(time.Unix(100, 0)) {
		t.Fatalf("the early message is stored as %v", stored)
	}
	for i, m := range []*sessionsv1.Message{before, after} {
		if stored[i+1].GetTime() == nil {
			t.Fatalf("%q is stored with no time", m.GetText())
		}
		at := stored[i+1].GetTime().AsTime()
		if at.Before(from.Add(-time.Second)) || at.After(to.Add(time.Second)) || !m.GetTime().AsTime().Equal(at) {
			t.Errorf("%q is stored at %v and holds %v, want the time of the write", m.GetText(), at, m.GetTime().AsTime())
		}
	}

	kept := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "out", ToolCallId: "call-0", ToolName: "terminal", Reasoning: "kept by Append"}
	if err := st.Append(ctx, id, kept); err != nil {
		t.Fatal(err)
	}
	batch := []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "reply", Reasoning: "thought"},
		{Role: sessionsv1.Role_ROLE_TOOL, Text: "out", ToolCallId: "call-1", ToolName: "terminal", Reasoning: "should not persist"},
	}
	if _, err := st.AppendBatch(ctx, id, 0, batch); err != nil {
		t.Fatal(err)
	}
	if batch[0].GetReasoning() != "thought" || batch[1].GetReasoning() != "" {
		t.Errorf("the batch holds the reasoning %q and %q, want thought and none", batch[0].GetReasoning(), batch[1].GetReasoning())
	}
	rows := map[int64]*sessionsv1.Message{}
	for _, m := range pruneRows(t, st, id, sessions.All) {
		rows[m.GetId()] = m
	}
	if got := rows[kept.GetId()].GetReasoning(); got != "kept by Append" {
		t.Errorf("the tool row Append stored holds the reasoning %q", got)
	}
	if got := rows[batch[0].GetId()].GetReasoning(); got != "thought" {
		t.Errorf("the assistant row of the batch holds the reasoning %q", got)
	}
	if row := rows[batch[1].GetId()]; row.GetReasoning() != "" || row.GetVersion() != batch[1].GetVersion() {
		t.Errorf("the tool row of the batch holds the reasoning %q and the version %q, want none and %q", row.GetReasoning(), row.GetVersion(),
			batch[1].GetVersion())
	}
}

// A summary ended a session only when its end has a time. A session whose end reason names a summary without an end time, which an import
// of a transcript can store, takes batches, guarded replacements and appends, as upstream's _ended_by_compression reads the end
func TestAppendTakesASessionWhoseSummaryEndHasNoTime(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t)
	ctx := t.Context()
	pruneExec(t, st, `UPDATE sessions SET ended_at = NULL, end_reason = ? WHERE id = ?`, sessions.EndCompression, id)
	if _, err := st.AppendBatch(ctx, id, 0, []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "batched"}}); err != nil {
		t.Fatalf("a batch for a session whose end has no time answered %v", err)
	}
	replacement := []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "batched"}, {Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "replaced"}}
	if err := st.Replace(ctx, id, sessions.ReplaceArchive, true, replacement); err != nil {
		t.Fatalf("a replacement for a session whose end has no time answered %v", err)
	}
	if err := st.Append(ctx, id, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "appended"}); err != nil {
		t.Fatalf("an append to a session whose end has no time answered %v", err)
	}
	if got := rowsTexts(pruneRows(t, st, id, sessions.Model)); !slices.Equal(got, []string{"batched", "replaced", "appended"}) {
		t.Errorf("the model reads %v", got)
	}
}

// A chunk that fails ends the batch with a *sessions.BatchError holding the outcomes of the chunks that committed. The failed message keeps
// the uid it was given before the first chunk, and no id of a rolled back insert
func TestAppendBatchFailureReportsTheCommittedChunks(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t)
	pruneExec(t, st, `CREATE TRIGGER batch_fail_chunk BEFORE INSERT ON messages WHEN new.content = 'boom'
		BEGIN SELECT RAISE(ABORT, 'the batch message was refused for the test'); END`)
	batch := []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "ok"}, {Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "boom"}}
	_, err := st.AppendBatch(t.Context(), id, 1, batch)
	var failed *sessions.BatchError
	if !errors.As(err, &failed) || len(failed.Done) != 1 || failed.Done[0].ID != batch[0].GetId() || failed.Done[0].Disposition != sessions.BatchAppended {
		t.Fatalf("the failed batch answered %v", err)
	}
	if batch[1].GetId() != 0 || batch[1].GetUid() == "" {
		t.Errorf("the failed message has id %d and uid %q", batch[1].GetId(), batch[1].GetUid())
	}
	if rows := mendRowCount(t, st, id); rows != 1 {
		t.Errorf("the session stores %d rows, want the committed one", rows)
	}
	if _, err := st.AppendBatch(t.Context(), id, 0, []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "x"}, nil}); !errors.As(err, &failed) {
		t.Errorf("a batch with a missing message answered %v", err)
	} else if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams {
		t.Errorf("a batch with a missing message refused with %v", err)
	}
}

// A result whose chunk fails before its own insert still carries the uid of its call, which a chunk before it stored, and a retry of the
// batch stores that uid (upstream test_batch_append_progress_contract.py
// test_the_tool_call_uids_stamped_before_chunking_come_back_on_the_failed_chunk and test_a_retry_after_stamping_the_progress_appends_nothing_twice)
func TestAppendBatchPairsAResultOfAFailedChunk(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t)
	pruneExec(t, st, `CREATE TRIGGER batch_pair_fail BEFORE INSERT ON messages WHEN new.content = 'boom'
		BEGIN SELECT RAISE(ABORT, 'the batch message was refused for the test'); END`)
	call, result := callMessage("call-1", "{}"), resultMessage("call-1", "r1")
	bad := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "boom"}
	batch := []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "u1"), call, bad, result}
	_, err := st.AppendBatch(t.Context(), id, 2, batch)
	var failed *sessions.BatchError
	if !errors.As(err, &failed) || len(failed.Done) != 2 {
		t.Fatalf("the batch whose second chunk fails answered %v", err)
	}
	uid := call.GetToolCalls()[0].GetUid()
	if uid == "" || result.GetId() != 0 || result.GetToolCallUid() != uid {
		t.Fatalf("the result of the failed chunk holds id %d and the call uid %q, want none and %q", result.GetId(), result.GetToolCallUid(), uid)
	}
	outcomes, err := st.AppendBatch(t.Context(), id, 2, []*sessionsv1.Message{result})
	if err != nil || len(outcomes) != 1 || outcomes[0].Disposition != sessions.BatchAppended {
		t.Fatalf("the retry of the result answered %v (%v)", outcomes, err)
	}
	if stored := pruneRows(t, st, id, sessions.Model); len(stored) != 3 || stored[2].GetToolCallUid() != uid {
		t.Errorf("the session holds %v, want the result stored with the call uid %q", stored, uid)
	}
}

// A message without a role, or whose merge marks are no counts, is refused before anything is stored, by a single append and by a batch
// whose bad message is in a later chunk (upstream test_new_message_rejects_an_empty_role and NewMessage's mark checks)
func TestAppendRefusesAMessageNoWriteStores(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	id := ownedTestSession(t, st)
	for label, bad := range map[string]*sessionsv1.Message{
		"no role":            {Text: "x"},
		"an unknown role":    {Role: sessionsv1.Role(99), Text: "x"},
		"a negative merge":   {Role: sessionsv1.Role_ROLE_USER, Text: "x", Merged: -1},
		"a negative unnamed": {Role: sessionsv1.Role_ROLE_USER, Text: "x", Unnamed: -2},
		"an absorbed id 0":   {Role: sessionsv1.Role_ROLE_USER, Text: "x", AbsorbedIds: []int64{3, 0}},
	} {
		err := st.Append(ctx, id, plainMessage(sessionsv1.Role_ROLE_USER, "kept out"), bad)
		if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams {
			t.Errorf("%s: a single append answered %v, want an invalid_params refusal", label, err)
		}
		_, err = st.AppendBatch(ctx, id, 1, []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "first chunk"), bad})
		batch, isBatch := errors.AsType[*sessions.BatchError](err)
		if refusal, ok := fault.Refused(err); !isBatch || len(batch.Done) != 0 || !ok || refusal.Reason != fault.ReasonInvalidParams {
			t.Errorf("%s: a batch answered %v, want an invalid_params refusal with no chunk done", label, err)
		}
	}
	if rows := rowsAll(t, st, id); len(rows) != 0 {
		t.Fatalf("refused writes stored %d rows", len(rows))
	}
}

// What a tool result says of the side effect of its call is stored with the result by a single append and by a batch, read back by every
// read, and kept by an export imported into another store, and a message without one reads none (upstream _message_row_params,
// _rows_to_conversation and the portability columns)
func TestAppendStoresTheEffectDisposition(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t)
	ctx := t.Context()
	timedOut := resultMessage("call-1", "timed out")
	timedOut.EffectDisposition = "unknown"
	if err := st.Append(ctx, id, callMessage("call-1", "{}"), timedOut); err != nil {
		t.Fatal(err)
	}
	blocked := resultMessage("call-2", "blocked")
	blocked.EffectDisposition = "none"
	if _, err := st.AppendBatch(ctx, id, 1, []*sessionsv1.Message{callMessage("call-2", "{}"), blocked, callMessage("call-3", "{}"),
		resultMessage("call-3", "ran")}); err != nil {
		t.Fatal(err)
	}
	want := []string{"", "unknown", "", "none", "", ""}
	effects := func(what string, list []*sessionsv1.Message) {
		t.Helper()
		got := make([]string, len(list))
		for i, m := range list {
			got[i] = m.GetEffectDisposition()
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s reads the effects %q, want %q", what, got, want)
		}
	}
	effects("the stored transcript", pruneRows(t, st, id, sessions.All))
	replayed, err := st.Conversation(ctx, id, sessions.Model, false)
	if err != nil {
		t.Fatal(err)
	}
	effects("the replay", replayed)
	transcripts, err := st.Export(ctx, &sessionsv1.ExportRequest{Filter: &sessionsv1.Filter{Ids: []string{id}}})
	if err != nil {
		t.Fatal(err)
	}
	data, err := export.JSONL(transcripts)
	if err != nil {
		t.Fatal(err)
	}
	other, _ := openTestStore(t, t.TempDir())
	if _, err := other.Import(ctx, "default", restoredBackup(t, data)); err != nil {
		t.Fatal(err)
	}
	effects("the import", pruneRows(t, other, id, sessions.All))
	// A prune keeps what the result says of the effect, and writes what its replacement says (upstream rewrite_pruned_rows writes every
	// column of the row but its identity and place)
	result := pruneRows(t, st, id, sessions.Model)[1]
	if n, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{{Original: result, Before: result,
		Replacement: prunedCopy(result, "[pruned]")}}, nil); err != nil || n != 1 {
		t.Fatalf("the prune of the result rewrote %d rows (%v)", n, err)
	}
	effects("the pruned transcript", pruneRows(t, st, id, sessions.Model))
	result = pruneRows(t, st, id, sessions.Model)[1]
	settled := prunedCopy(result, "[pruned]")
	settled.EffectDisposition = "none"
	if n, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{{Original: result, Before: result, Replacement: settled}}, nil); err != nil ||
		n != 1 {
		t.Fatalf("the prune of the effect rewrote %d rows (%v)", n, err)
	}
	want[1] = "none"
	effects("the transcript with the effect rewritten", pruneRows(t, st, id, sessions.Model))
}

// A batch append writes under the guards of a transcript append that holds no turn lease: a session the store does not have is not found,
// and a session a summary ended refuses with its tip and stores nothing
func TestAppendBatchRefusals(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t)
	message := func() []*sessionsv1.Message {
		return []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "late"}}
	}
	if _, err := st.AppendBatch(t.Context(), "missing", 0, message()); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("a batch for a missing session answered %v", err)
	}
	pruneExec(t, st, `UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, id)
	_, err := st.AppendBatch(t.Context(), id, 0, message())
	var closed *fault.CompressionClosed
	if !errors.As(err, &closed) || closed.Session != id || closed.Tip != id {
		t.Fatalf("a batch for a closed session answered %v", err)
	}
	if rows := mendRowCount(t, st, id); rows != 0 {
		t.Errorf("the refused batch stored %d rows", rows)
	}
}

// Text that is no UTF-8, such as a lone surrogate a scraped page left, is stored as UTF-8 with the replacement character wherever the
// message holds it, so the append lands, a read hands out a message protobuf can send, and the message's version is its row's (upstream
// test_transcript_reads.py TestLoneSurrogates). A carrier key that was UTF-8 keeps its entry when another key takes the same UTF-8 form
func TestInsertStoresEveryTextAsUTF8(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t)
	// replaced is the replacement character in UTF-8
	dirty, replaced := "scraped \xed\xa0\xb5 price", "\xef\xbf\xbd"
	clean := "scraped " + replaced + " price"
	m := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: dirty, Sent: dirty, Shown: dirty, Display: dirty,
		Attachments: []*sessionsv1.Attachment{{Reference: dirty, Failure: dirty}}}
	if _, err := st.AppendBatch(t.Context(), id, 0, []*sessionsv1.Message{m}); err != nil {
		t.Fatal(err)
	}
	row := pruneRows(t, st, id, sessions.All)[0]
	if row.GetSent() != clean || row.GetShown() != clean || row.GetDisplay() != clean || row.GetAttachments()[0].GetReference() != clean ||
		row.GetAttachments()[0].GetFailure() != clean || row.GetVersion() != m.GetVersion() {
		t.Errorf("the row holds %q, %q, %q", row.GetSent(), row.GetShown(), row.GetDisplay())
	}
	if _, err := proto.Marshal(row); err != nil {
		t.Errorf("the stored message can't be sent: %v", err)
	}
	tool := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "out", ToolCallId: "call\xff", ToolName: "term\xffinal", Reasoning: "x\xff"}
	if err := st.Append(t.Context(), id, tool); err != nil {
		t.Fatal(err)
	}
	if read := pruneRows(t, st, id, sessions.All)[1]; read.GetToolName() != "term"+replaced+"inal" || read.GetToolCallId() != "call"+replaced ||
		read.GetReasoning() != "x"+replaced || read.GetVersion() != tool.GetVersion() {
		t.Errorf("the tool row holds %q, %q, %q", read.GetToolCallId(), read.GetToolName(), read.GetReasoning())
	}
	carried := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "kept", Uid: "uid\xff", EffectDisposition: "none\xff",
		Carriers: map[string][]byte{"wire\xff": []byte("a"), "wire" + replaced: []byte("b"), "other\xed\xa0\xb5": []byte("c")}}
	if err := st.Append(t.Context(), id, carried); err != nil {
		t.Fatal(err)
	}
	read := pruneRows(t, st, id, sessions.All)[2]
	if read.GetUid() != "uid"+replaced || read.GetEffectDisposition() != "none"+replaced || read.GetVersion() != carried.GetVersion() ||
		len(read.GetCarriers()) != 2 || string(read.GetCarriers()["wire"+replaced]) != "b" || string(read.GetCarriers()["other"+replaced]) != "c" {
		t.Errorf("the row holds the uid %q, the effect %q and the carriers %q", read.GetUid(), read.GetEffectDisposition(), read.GetCarriers())
	}
	if _, err := proto.Marshal(read); err != nil {
		t.Errorf("the stored message with carriers can't be sent: %v", err)
	}
}
