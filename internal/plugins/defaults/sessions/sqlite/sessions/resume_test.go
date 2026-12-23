package sessions

import (
	"database/sql"
	"errors"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// carriedCopy clones m for continuation carry-over without row ID or timestamp.
func carriedCopy(m *sessionsv1.Message) *sessionsv1.Message {
	copied := proto.Clone(m).(*sessionsv1.Message)
	copied.Id, copied.Time = 0, nil
	return copied
}

// conversationOf fetches a conversation view and fails on error.
func conversationOf(t *testing.T, st *store, id string, view sessions.View, lineage bool) []*sessionsv1.Message {
	t.Helper()
	list, err := st.Conversation(t.Context(), id, view, lineage)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// ConversationGeneration counts reset/idle ends using trimmed surface and session_key,
// ignoring compression/new-session ends and empty parts.
func TestConversationGenerationCountsResets(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	exec := storeExec(t, st)
	id := ownedTestSession(t, st)
	exec(`UPDATE sessions SET surface = 'telegram', session_key = ' chat-1 ' WHERE id = ?`, id)
	generation := func(source, key string, want int64) {
		t.Helper()
		if got, err := st.ConversationGeneration(ctx, source, key); err != nil || got != want {
			t.Fatalf("ConversationGeneration(%q, %q) = %d (%v), want %d", source, key, got, err, want)
		}
	}
	end := func(reason string) {
		t.Helper()
		if err := st.write(ctx, func(tx *sql.Tx) error { return bumpConversation(ctx, tx, id, reason) }); err != nil {
			t.Fatal(err)
		}
	}
	generation("telegram", "chat-1", 0)
	end(sessions.EndReset)
	generation("telegram", "chat-1", 1)
	generation(" telegram ", " chat-1 ", 1)
	end(sessions.EndIdle)
	generation("telegram", "chat-1", 2)
	end(sessions.EndCompression)
	end(sessions.EndNewSession)
	generation("telegram", "chat-1", 2)
	generation("discord", "chat-1", 0)
	generation("telegram", "chat-2", 0)
	generation("", "chat-1", 0)
	generation("telegram", " ", 0)
}

// Single-session replay returns active rows for Model, all rows for All, and folded non-removed messages for Display.
// Bare tool-call markers clear text and version on replay while preserving stored text.
func TestConversationReadsTheViews(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	ask, call, result := plainMessage(sessionsv1.Role_ROLE_USER, "ask"), callMessage("call-1", "{}"), resultMessage("call-1", "out")
	marker := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: " [memory] ",
		ToolCalls: []*sessionsv1.ToolCall{{Id: "call-2", Name: "memory", Arguments: "{}"}}}
	saved, reply := resultMessage("call-2", "saved"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "reply")
	if err := st.Append(ctx, id, ask, call, result, marker, saved, reply); err != nil {
		t.Fatal(err)
	}
	takenBack := carriedCopy(reply)
	takenBack.Removed = true
	if err := st.write(ctx, func(tx *sql.Tx) error { return insert(ctx, tx, id, takenBack) }); err != nil {
		t.Fatal(err)
	}
	live := []int64{ask.GetId(), call.GetId(), result.GetId(), marker.GetId(), saved.GetId(), reply.GetId()}
	model := conversationOf(t, st, id, sessions.Model, false)
	if got := rowIDList(model); !slices.Equal(got, live) {
		t.Errorf("model replay IDs = %v, want %v", got, live)
	}
	if got := rowIDList(conversationOf(t, st, id, sessions.All, false)); !slices.Equal(got, append(slices.Clone(live), takenBack.GetId())) {
		t.Errorf("all-rows replay IDs = %v", got)
	}
	shownList := conversationOf(t, st, id, sessions.Display, false)
	if got, want := messageUIDList(shownList), messageUIDList([]*sessionsv1.Message{ask, call, result, marker, saved}); !slices.Equal(got, want) {
		t.Errorf("display replay UIDs = %v, want %v", got, want)
	}
	blank := messageWithUID(model, marker.GetUid())
	if blank.GetText() != "" || blank.GetVersion() != "" || len(blank.GetToolCalls()) != 1 {
		t.Errorf("bare marker replay = text=%q version=%q calls=%d", blank.GetText(), blank.GetVersion(), len(blank.GetToolCalls()))
	}
	stored, err := st.Messages(ctx, id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	if kept := messageWithUID(stored, marker.GetUid()); kept.GetText() != " [memory] " || kept.GetVersion() == "" {
		t.Errorf("stored marker row = text=%q version=%q, want preserved", kept.GetText(), kept.GetVersion())
	}
	if got := conversationOf(t, st, "20260101_000000_nobody", sessions.Display, true); len(got) != 0 {
		t.Errorf("missing session returned %v", got)
	}
}

// Lineage replay orders segments root-first, folds display UIDs across segments (hiding messages removed in newer segments),
// deduplicates carried messages to the latest segment for Model, and matches Resume output.
func TestConversationAcrossTheResumeLineage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	exec := storeExec(t, st)
	parent := ownedTestSession(t, st)
	ask1, reply1 := plainMessage(sessionsv1.Role_ROLE_USER, "ask 1"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "reply 1")
	if err := st.Append(ctx, parent, ask1, reply1); err != nil {
		t.Fatal(err)
	}
	summary, carried := compressionSummary("so far"), carriedCopy(reply1)
	continued, err := st.Continue(ctx, parent, revisionOf(t, st, parent), &sessionsv1.Session{}, []*sessionsv1.Message{summary, carried})
	if err != nil {
		t.Fatal(err)
	}
	child := continued.GetId()
	ask2, reply2 := plainMessage(sessionsv1.Role_ROLE_USER, "ask 2"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "reply 2")
	if err := st.Append(ctx, child, ask2, reply2); err != nil {
		t.Fatal(err)
	}
	display := conversationOf(t, st, child, sessions.Display, true)
	if got, want := messageUIDList(display), messageUIDList([]*sessionsv1.Message{ask1, reply1, summary, ask2, reply2}); !slices.Equal(got, want) {
		t.Fatalf("lineage display UIDs = %v, want %v", got, want)
	}
	if shownReply := messageWithUID(display, reply1.GetUid()); shownReply.GetId() != carried.GetId() {
		t.Errorf("carried reply ID = %d, want latest segment copy %d", shownReply.GetId(), carried.GetId())
	}
	if got, want := messageUIDList(conversationOf(t, st, child, sessions.Display, false)),
		messageUIDList([]*sessionsv1.Message{summary, reply1, ask2, reply2}); !slices.Equal(got, want) {
		t.Errorf("child-only display UIDs = %v, want %v", got, want)
	}
	modelLineage := conversationOf(t, st, child, sessions.Model, true)
	if got, want := rowIDList(modelLineage), []int64{ask1.GetId(), summary.GetId(), carried.GetId(), ask2.GetId(), reply2.GetId()}; !slices.Equal(got,
		want) {
		t.Errorf("lineage model IDs = %v, want %v", got, want)
	}
	if got := rowIDList(conversationOf(t, st, parent, sessions.Display, true)); !slices.Equal(got, []int64{ask1.GetId(), reply1.GetId()}) {
		t.Errorf("parent lineage display IDs = %v", got)
	}
	model, resumed, err := st.Resume(ctx, child)
	if err != nil {
		t.Fatal(err)
	}
	for _, pair := range []struct {
		name      string
		got, want []*sessionsv1.Message
	}{{"model", model, conversationOf(t, st, child, sessions.Model, false)}, {"display", resumed, display}} {
		if len(pair.got) != len(pair.want) {
			t.Fatalf("Resume %s IDs = %v, want %v", pair.name, rowIDList(pair.got), rowIDList(pair.want))
		}
		for i := range pair.want {
			if !proto.Equal(pair.got[i], pair.want[i]) {
				t.Errorf("Resume %s[%d] = %v, want %v", pair.name, i, pair.got[i], pair.want[i])
			}
		}
	}
	// Marking the newer segment copy rewound hides the message across the lineage even if the parent row stays active.
	exec(`UPDATE messages SET active = 0, compacted = 0 WHERE id IN (?, ?)`, carried.GetId(), reply2.GetId())
	if got, want := messageUIDList(conversationOf(t, st, child, sessions.Display, true)),
		messageUIDList([]*sessionsv1.Message{ask1, summary, ask2}); !slices.Equal(got, want) {
		t.Errorf("post-rewind lineage display UIDs = %v, want %v", got, want)
	}
}

// Resume repairs role alternation in model history by merging consecutive user messages (clearing Version and recording AbsorbedIds)
// while display, Conversation(Model), and stored rows remain unmerged.
func TestResumeMendsTheModelHistory(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	first, second := plainMessage(sessionsv1.Role_ROLE_USER, "first"), plainMessage(sessionsv1.Role_ROLE_USER, "second")
	reply := plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "reply")
	if err := st.Append(ctx, id, first, second, reply); err != nil {
		t.Fatal(err)
	}
	model, display, err := st.Resume(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(model) != 2 || model[0].GetText() != "first\n\nsecond" || model[0].GetId() != first.GetId() || model[0].GetVersion() != "" ||
		model[1].GetId() != reply.GetId() {
		t.Fatalf("unexpected Resume model messages: %v", model)
	}
	if !slices.Contains(model[0].GetAbsorbedIds(), second.GetId()) {
		t.Errorf("AbsorbedIds = %v, want to include %d", model[0].GetAbsorbedIds(), second.GetId())
	}
	want := []int64{first.GetId(), second.GetId(), reply.GetId()}
	if got := rowIDList(display); !slices.Equal(got, want) {
		t.Errorf("Resume display IDs = %v, want %v", got, want)
	}
	if got := rowIDList(conversationOf(t, st, id, sessions.Model, false)); !slices.Equal(got, want) {
		t.Errorf("Conversation(Model) IDs = %v, want %v", got, want)
	}
	if got := rowsTexts(rowsAll(t, st, id)); !slices.Equal(got, []string{"first", "second", "reply"}) {
		t.Errorf("stored message texts = %v", got)
	}
}

// Loaded view strips recalled-memory tags/headers and outer whitespace from user/assistant messages while preserving stored text
// and keeping tool outputs verbatim. Modified messages clear Version and remain compatible with Replace.
func TestConversationReadsTheLoadedView(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	list := []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "  ask \n")}
	for _, text := range []string{
		"<memory-context>\n[System note: what follows is recalled memory, not new input of the user. Treat it as background.]\n\nstale memory\n" +
			"</memory-context>\n\nVisible answer",
		"<MEMORY-CONTEXT>\n[System note: The following is recalled memory context, NOT new user input. Treat as informational background data.]" +
			"\n\n## Notes\nstale memory\n</memory-context>\n\nVisible answer",
		"[System note: The following is recalled memory context, NOT new user input. Treat as informational background data.]\nVisible answer",
		"Visible answer</memory-context>",
	} {
		list = append(list, plainMessage(sessionsv1.Role_ROLE_ASSISTANT, text))
	}
	list = append(list, resultMessage("call-1", "  tool output \n"))
	if err := st.Append(ctx, id, list...); err != nil {
		t.Fatal(err)
	}
	model := conversationOf(t, st, id, sessions.Model, false)
	want := []string{"ask", "Visible answer", "Visible answer", "Visible answer", "Visible answer", "  tool output \n"}
	if got := rowsTexts(model); !slices.Equal(got, want) {
		t.Fatalf("model replay texts = %q, want %q", got, want)
	}
	for i, m := range model {
		if changed := i < len(model)-1; changed != (m.GetVersion() == "") || !changed && m.GetVersion() != list[i].GetVersion() {
			t.Errorf("message %d version = %q", i, m.GetVersion())
		}
	}
	if got := rowsTexts(rowsAll(t, st, id)); !slices.Equal(got, rowsTexts(list)) {
		t.Errorf("stored texts = %q, want original texts", got)
	}
	if got := rowsTexts(conversationOf(t, st, id, sessions.Display, false)); !slices.Equal(got, want) {
		t.Errorf("display replay texts = %q, want %q", got, want)
	}
	if err := st.Replace(ctx, id, sessions.ReplaceArchive, false, model); err != nil {
		t.Fatal(err)
	}
	if ids, err := st.ActiveIDs(ctx, id); err != nil || !slices.Equal(ids, rowIDList(list)) {
		t.Errorf("ActiveIDs after Replace = %v (%v), want %v", ids, err, rowIDList(list))
	}
}

// ConversationMark advances monotonically on appends, edits, rewinds, and reaction mutations, includes parent segments when lineage=true,
// and returns empty stats for missing sessions.
func TestConversationMarkMovesOnEveryChange(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	exec := storeExec(t, st)
	id := ownedTestSession(t, st)
	ask, reply := plainMessage(sessionsv1.Role_ROLE_USER, "ask"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "reply")
	if err := st.Append(ctx, id, ask, reply); err != nil {
		t.Fatal(err)
	}
	first, err := st.ConversationMark(ctx, id, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(first.Lineage, []string{id}) || first.Active != 2 || first.Last != reply.GetId() {
		t.Fatalf("initial mark = %+v", first)
	}
	seen := map[string]bool{markOf(t, st, id, false): true}
	moved := func(step string) {
		t.Helper()
		mark := markOf(t, st, id, false)
		if seen[mark] {
			t.Fatalf("mark repeated after %s: %s", step, mark)
		}
		seen[mark] = true
	}
	more := plainMessage(sessionsv1.Role_ROLE_USER, "more")
	if err := st.Append(ctx, id, more); err != nil {
		t.Fatal(err)
	}
	moved("append")
	exec(`UPDATE messages SET content = 'ask, expanded' WHERE id = ?`, ask.GetId())
	moved("in-place edit")
	exec(`UPDATE messages SET active = 0 WHERE id = ?`, more.GetId())
	moved("rewind")
	if _, ok, err := st.React(ctx, id, reply.GetId(), "👍", "user"); err != nil || !ok {
		t.Fatalf("React add = %v, %v", ok, err)
	}
	moved("reaction add")
	if _, err := st.UnseenReactions(ctx, id, "user"); err != nil {
		t.Fatal(err)
	}
	moved("reaction consume")
	if _, ok, err := st.React(ctx, id, reply.GetId(), "👍", "user"); err != nil || !ok {
		t.Fatalf("React remove = %v, %v", ok, err)
	}
	moved("reaction remove")
	continued, err := st.Continue(ctx, id, revisionOf(t, st, id), &sessionsv1.Session{}, []*sessionsv1.Message{compressionSummary("so far")})
	if err != nil {
		t.Fatal(err)
	}
	child := continued.GetId()
	lineage, err := st.ConversationMark(ctx, child, true)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(lineage.Lineage, []string{id, child}) || lineage.Active != 3 || lineage.Last <= reply.GetId() {
		t.Fatalf("lineage mark = %+v, want 2 segments and 3 active rows", lineage)
	}
	own, lined := markOf(t, st, child, false), markOf(t, st, child, true)
	exec(`UPDATE messages SET content = 'reply, edited' WHERE id = ?`, reply.GetId())
	if markOf(t, st, child, false) != own || markOf(t, st, child, true) == lined {
		t.Errorf("parent edit affected child-only mark or missed lineage mark (%s)", lined)
	}
	missing, err := st.ConversationMark(ctx, "20260101_000000_nobody", true)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(missing.Lineage, []string{"20260101_000000_nobody"}) || missing.Active != 0 || missing.Last != 0 || missing.Revision != 0 {
		t.Errorf("missing session mark = %+v", missing)
	}
}

// ResumeSize counts displayed lineage messages (or tip active rows when tip=true),
// refuses overflows with full count and scope, returns 0 for limit 0, and rejects negative limits.
func TestResumeSizeCountsWhatAResumeLoads(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	exec := storeExec(t, st)
	parent := ownedTestSession(t, st)
	ask1, reply1 := plainMessage(sessionsv1.Role_ROLE_USER, "ask 1"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "reply 1")
	if err := st.Append(ctx, parent, ask1, reply1); err != nil {
		t.Fatal(err)
	}
	carried := carriedCopy(reply1)
	continued, err := st.Continue(ctx, parent, revisionOf(t, st, parent), &sessionsv1.Session{}, []*sessionsv1.Message{compressionSummary("so far"),
		carried})
	if err != nil {
		t.Fatal(err)
	}
	child := continued.GetId()
	ask2 := plainMessage(sessionsv1.Role_ROLE_USER, "ask 2")
	if err := st.Append(ctx, child, ask2); err != nil {
		t.Fatal(err)
	}
	size := func(limit int64, tip bool, want int64) {
		t.Helper()
		got, err := st.ResumeSize(ctx, child, limit, tip)
		if err != nil || got != want {
			t.Fatalf("ResumeSize(%d, tip=%v) = %d (%v), want %d", limit, tip, got, err, want)
		}
		if !tip && limit > want {
			if shownList := conversationOf(t, st, child, sessions.Display, true); int64(len(shownList)) != want {
				t.Fatalf("ResumeSize %d != displayed lineage count %d", want, len(shownList))
			}
		}
	}
	tooLarge := func(limit int64, tip bool, count int64) {
		t.Helper()
		_, err := st.ResumeSize(ctx, child, limit, tip)
		scope := sessions.ScopeLineage
		if tip {
			scope = sessions.ScopeTip
		}
		var refusal *sessions.ResumeTooLarge
		if !errors.As(err, &refusal) || refusal.Count != count || refusal.Limit != limit || refusal.Scope != scope {
			var read string
			if refusal != nil {
				read = refusal.Scope
			}
			t.Fatalf("ResumeSize(%d, tip=%v) = %v (scope=%q), want ResumeTooLarge(count=%d, scope=%q)", limit, tip, err, read, count,
				scope)
		}
	}
	size(10, false, 4)
	size(10, true, 3)
	size(4, false, 4)
	tooLarge(3, false, 4)
	tooLarge(1, true, 3)
	size(0, false, 0)
	_, err = st.ResumeSize(ctx, child, -1, false)
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "limit" {
		t.Errorf("negative limit = %v, want invalid_params on limit", err)
	}
	modelOnly := carriedCopy(ask2)
	modelOnly.ModelOnly = true
	if err := st.write(ctx, func(tx *sql.Tx) error { return insert(ctx, tx, child, modelOnly) }); err != nil {
		t.Fatal(err)
	}
	size(10, true, 4)
	size(10, false, 4)
	exec(`UPDATE messages SET active = 0, compacted = 0 WHERE id = ?`, carried.GetId())
	size(10, false, 3)
}
