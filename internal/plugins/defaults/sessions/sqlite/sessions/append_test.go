package sessions

import (
	"errors"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/export"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// AppendBatch writes chunks in order and returns one outcome per message. It assigns message and tool-call UIDs before the
// first chunk so tool results pair across chunk boundaries, and a nil/empty batch writes nothing.
func TestAppendBatchStoresChunksInOrder(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t)
	if got, err := st.AppendBatch(t.Context(), id, 1, nil); err != nil || got != nil {
		t.Fatalf("empty batch returned %v, %v", got, err)
	}
	batch := pruneTurnMessages()
	outcomes, err := st.AppendBatch(t.Context(), id, 1, batch)
	if err != nil || len(outcomes) != len(batch) {
		t.Fatalf("batch returned %v, %v", outcomes, err)
	}
	for i, got := range outcomes {
		if got.Disposition != sessions.BatchAppended || got.ID != batch[i].GetId() || got.Version == "" || got.Version != batch[i].GetVersion() ||
			i > 0 && got.ID <= outcomes[i-1].ID || batch[i].GetUid() == "" {
			t.Fatalf("message %d returned %+v", i, got)
		}
	}
	call := batch[1].GetToolCalls()[0].GetUid()
	if call == "" || batch[2].GetToolCallUid() != call {
		t.Fatalf("result ToolCallUid = %q, want %q", batch[2].GetToolCallUid(), call)
	}
	stored := pruneRows(t, st, id, sessions.Model)
	if len(stored) != 3 || stored[2].GetToolCallUid() != call || stored[1].GetToolCalls()[0].GetUid() != call {
		t.Fatalf("stored turn = %v", stored)
	}
	if n := readCount(t, st, `SELECT message_count FROM sessions WHERE id = ?`, id); n != 3 {
		t.Errorf("message_count = %d, want 3", n)
	}
	if n := readCount(t, st, `SELECT tool_call_count FROM sessions WHERE id = ?`, id); n != 1 {
		t.Errorf("tool_call_count = %d, want 1", n)
	}
}

// insert preserves timestamps inside the trust window and clamps out-of-window or missing timestamps to write time.
// Append retains reasoning on every role, whereas AppendBatch keeps reasoning only on assistant messages.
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
		t.Fatalf("early message stored as %v", stored)
	}
	for i, m := range []*sessionsv1.Message{before, after} {
		if stored[i+1].GetTime() == nil {
			t.Fatalf("%q stored with nil time", m.GetText())
		}
		at := stored[i+1].GetTime().AsTime()
		if at.Before(from.Add(-time.Second)) || at.After(to.Add(time.Second)) || !m.GetTime().AsTime().Equal(at) {
			t.Errorf("%q stored at %v (msg=%v), want write time", m.GetText(), at, m.GetTime().AsTime())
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
		t.Errorf("batch reasoning = %q and %q, want thought and empty", batch[0].GetReasoning(), batch[1].GetReasoning())
	}
	rows := map[int64]*sessionsv1.Message{}
	for _, m := range pruneRows(t, st, id, sessions.All) {
		rows[m.GetId()] = m
	}
	if got := rows[kept.GetId()].GetReasoning(); got != "kept by Append" {
		t.Errorf("Append tool row reasoning = %q", got)
	}
	if got := rows[batch[0].GetId()].GetReasoning(); got != "thought" {
		t.Errorf("batch assistant row reasoning = %q", got)
	}
	if row := rows[batch[1].GetId()]; row.GetReasoning() != "" || row.GetVersion() != batch[1].GetVersion() {
		t.Errorf("batch tool row reasoning=%q version=%q, want empty and %q", row.GetReasoning(), row.GetVersion(),
			batch[1].GetVersion())
	}
}

// Compression-ended detection requires both end_reason=compression and a non-null ended_at timestamp; an imported row without ended_at
// still accepts batches, replacements, and appends (upstream _ended_by_compression).
func TestAppendTakesASessionWhoseSummaryEndHasNoTime(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t)
	ctx := t.Context()
	pruneExec(t, st, `UPDATE sessions SET ended_at = NULL, end_reason = ? WHERE id = ?`, sessions.EndCompression, id)
	if _, err := st.AppendBatch(ctx, id, 0, []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "batched"}}); err != nil {
		t.Fatalf("AppendBatch returned %v", err)
	}
	replacement := []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "batched"}, {Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "replaced"}}
	if err := st.Replace(ctx, id, sessions.ReplaceArchive, true, replacement); err != nil {
		t.Fatalf("Replace returned %v", err)
	}
	if err := st.Append(ctx, id, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "appended"}); err != nil {
		t.Fatalf("Append returned %v", err)
	}
	if got := rowsTexts(pruneRows(t, st, id, sessions.Model)); !slices.Equal(got, []string{"batched", "replaced", "appended"}) {
		t.Errorf("model messages = %v", got)
	}
}

// A failing chunk returns *sessions.BatchError with outcomes from prior committed chunks, retaining generated UIDs
// without assigning row IDs for rolled-back inserts.
func TestAppendBatchFailureReportsTheCommittedChunks(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t)
	pruneExec(t, st, `CREATE TRIGGER batch_fail_chunk BEFORE INSERT ON messages WHEN new.content = 'boom'
		BEGIN SELECT RAISE(ABORT, 'batch message rejected for test'); END`)
	batch := []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "ok"}, {Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "boom"}}
	_, err := st.AppendBatch(t.Context(), id, 1, batch)
	var failed *sessions.BatchError
	if !errors.As(err, &failed) || len(failed.Done) != 1 || failed.Done[0].ID != batch[0].GetId() || failed.Done[0].Disposition != sessions.BatchAppended {
		t.Fatalf("failed batch returned %v", err)
	}
	if batch[1].GetId() != 0 || batch[1].GetUid() == "" {
		t.Errorf("failed message id=%d uid=%q", batch[1].GetId(), batch[1].GetUid())
	}
	if rows := mendRowCount(t, st, id); rows != 1 {
		t.Errorf("stored %d rows, want 1 committed row", rows)
	}
	if _, err := st.AppendBatch(t.Context(), id, 0, []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "x"}, nil}); !errors.As(err, &failed) {
		t.Errorf("batch with nil element returned %v", err)
	} else if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams {
		t.Errorf("batch with nil element refused with %v", err)
	}
}

// A failed-chunk tool result retains the call UID from an earlier committed chunk so a subsequent retry stores it properly
// (upstream test_batch_append_progress_contract.py).
func TestAppendBatchPairsAResultOfAFailedChunk(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t)
	pruneExec(t, st, `CREATE TRIGGER batch_pair_fail BEFORE INSERT ON messages WHEN new.content = 'boom'
		BEGIN SELECT RAISE(ABORT, 'batch message rejected for test'); END`)
	call, result := callMessage("call-1", "{}"), resultMessage("call-1", "r1")
	bad := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "boom"}
	batch := []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "u1"), call, bad, result}
	_, err := st.AppendBatch(t.Context(), id, 2, batch)
	var failed *sessions.BatchError
	if !errors.As(err, &failed) || len(failed.Done) != 2 {
		t.Fatalf("failed second chunk returned %v", err)
	}
	uid := call.GetToolCalls()[0].GetUid()
	if uid == "" || result.GetId() != 0 || result.GetToolCallUid() != uid {
		t.Fatalf("failed result id=%d ToolCallUid=%q, want 0 and %q", result.GetId(), result.GetToolCallUid(), uid)
	}
	outcomes, err := st.AppendBatch(t.Context(), id, 2, []*sessionsv1.Message{result})
	if err != nil || len(outcomes) != 1 || outcomes[0].Disposition != sessions.BatchAppended {
		t.Fatalf("retry returned %v (%v)", outcomes, err)
	}
	if stored := pruneRows(t, st, id, sessions.Model); len(stored) != 3 || stored[2].GetToolCallUid() != uid {
		t.Errorf("stored rows = %v, want result ToolCallUid %q", stored, uid)
	}
}

// Messages without a valid role or with negative/zero merge metadata are rejected before any writes in both Append and AppendBatch
// (upstream test_new_message_rejects_an_empty_role).
func TestAppendRefusesAMessageNoWriteStores(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	id := ownedTestSession(t, st)
	for label, bad := range map[string]*sessionsv1.Message{
		"missing role":     {Text: "x"},
		"unknown role":     {Role: sessionsv1.Role(99), Text: "x"},
		"negative merge":   {Role: sessionsv1.Role_ROLE_USER, Text: "x", Merged: -1},
		"negative unnamed": {Role: sessionsv1.Role_ROLE_USER, Text: "x", Unnamed: -2},
		"absorbed id 0":    {Role: sessionsv1.Role_ROLE_USER, Text: "x", AbsorbedIds: []int64{3, 0}},
	} {
		err := st.Append(ctx, id, plainMessage(sessionsv1.Role_ROLE_USER, "kept out"), bad)
		if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams {
			t.Errorf("%s: Append returned %v, want invalid_params refusal", label, err)
		}
		_, err = st.AppendBatch(ctx, id, 1, []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "first chunk"), bad})
		batch, isBatch := errors.AsType[*sessions.BatchError](err)
		if refusal, ok := fault.Refused(err); !isBatch || len(batch.Done) != 0 || !ok || refusal.Reason != fault.ReasonInvalidParams {
			t.Errorf("%s: AppendBatch returned %v, want invalid_params refusal with 0 done", label, err)
		}
	}
	if rows := rowsAll(t, st, id); len(rows) != 0 {
		t.Fatalf("refused writes stored %d rows", len(rows))
	}
}

// EffectDisposition persists across Append, AppendBatch, reads, export/import, and RewritePruned (upstream _message_row_params).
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
			t.Fatalf("%s effects = %q, want %q", what, got, want)
		}
	}
	effects("stored transcript", pruneRows(t, st, id, sessions.All))
	replayed, err := st.Conversation(ctx, id, sessions.Model, false)
	if err != nil {
		t.Fatal(err)
	}
	effects("replay", replayed)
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
	effects("import", pruneRows(t, other, id, sessions.All))
	// Pruning preserves EffectDisposition unless explicitly updated by the replacement (upstream rewrite_pruned_rows).
	result := pruneRows(t, st, id, sessions.Model)[1]
	if n, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{{Original: result, Before: result,
		Replacement: prunedCopy(result, "[pruned]")}}, nil); err != nil || n != 1 {
		t.Fatalf("RewritePruned rewrote %d rows (%v)", n, err)
	}
	effects("pruned transcript", pruneRows(t, st, id, sessions.Model))
	result = pruneRows(t, st, id, sessions.Model)[1]
	settled := prunedCopy(result, "[pruned]")
	settled.EffectDisposition = "none"
	if n, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{{Original: result, Before: result, Replacement: settled}}, nil); err != nil ||
		n != 1 {
		t.Fatalf("RewritePruned on effect rewrote %d rows (%v)", n, err)
	}
	want[1] = "none"
	effects("rewritten effect transcript", pruneRows(t, st, id, sessions.Model))
}

// AppendBatch enforces missing-session ErrNotFound and CompressionClosed guards without requiring a turn lease.
func TestAppendBatchRefusals(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t)
	message := func() []*sessionsv1.Message {
		return []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "late"}}
	}
	if _, err := st.AppendBatch(t.Context(), "missing", 0, message()); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("AppendBatch on missing session returned %v", err)
	}
	pruneExec(t, st, `UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, id)
	_, err := st.AppendBatch(t.Context(), id, 0, message())
	var closed *fault.CompressionClosed
	if !errors.As(err, &closed) || closed.Session != id || closed.Tip != id {
		t.Fatalf("AppendBatch on closed session returned %v", err)
	}
	if rows := mendRowCount(t, st, id); rows != 0 {
		t.Errorf("refused batch stored %d rows", rows)
	}
}

// Non-UTF-8 text (such as lone surrogates) is sanitized to replacement characters on insert so protobuf marshaling succeeds
// (upstream test_transcript_reads.py TestLoneSurrogates). Valid UTF-8 carrier keys win on collision after normalization.
func TestInsertStoresEveryTextAsUTF8(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t)
	// replaced is the UTF-8 replacement character.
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
		t.Errorf("row fields = %q, %q, %q", row.GetSent(), row.GetShown(), row.GetDisplay())
	}
	if _, err := proto.Marshal(row); err != nil {
		t.Errorf("proto.Marshal failed: %v", err)
	}
	tool := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "out", ToolCallId: "call\xff", ToolName: "term\xffinal", Reasoning: "x\xff"}
	if err := st.Append(t.Context(), id, tool); err != nil {
		t.Fatal(err)
	}
	if read := pruneRows(t, st, id, sessions.All)[1]; read.GetToolName() != "term"+replaced+"inal" || read.GetToolCallId() != "call"+replaced ||
		read.GetReasoning() != "x"+replaced || read.GetVersion() != tool.GetVersion() {
		t.Errorf("tool row fields = %q, %q, %q", read.GetToolCallId(), read.GetToolName(), read.GetReasoning())
	}
	carried := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "kept", Uid: "uid\xff", EffectDisposition: "none\xff",
		Carriers: map[string][]byte{"wire\xff": []byte("a"), "wire" + replaced: []byte("b"), "other\xed\xa0\xb5": []byte("c")}}
	if err := st.Append(t.Context(), id, carried); err != nil {
		t.Fatal(err)
	}
	read := pruneRows(t, st, id, sessions.All)[2]
	if read.GetUid() != "uid"+replaced || read.GetEffectDisposition() != "none"+replaced || read.GetVersion() != carried.GetVersion() ||
		len(read.GetCarriers()) != 2 || string(read.GetCarriers()["wire"+replaced]) != "b" || string(read.GetCarriers()["other"+replaced]) != "c" {
		t.Errorf("row uid=%q effect=%q carriers=%q", read.GetUid(), read.GetEffectDisposition(), read.GetCarriers())
	}
	if _, err := proto.Marshal(read); err != nil {
		t.Errorf("proto.Marshal with carriers failed: %v", err)
	}
}
