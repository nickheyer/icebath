package sessions

import (
	"database/sql"
	"errors"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// carriedCopy returns a copy of a stored message as a continuation carries it: the same uid, no id and no time
func carriedCopy(m *sessionsv1.Message) *sessionsv1.Message {
	copied := proto.Clone(m).(*sessionsv1.Message)
	copied.Id, copied.Time = 0, nil
	return copied
}

// conversationOf reads a replay of the session and fails the test on an error
func conversationOf(t *testing.T, st *store, id string, view sessions.View, lineage bool) []*sessionsv1.Message {
	t.Helper()
	list, err := st.Conversation(t.Context(), id, view, lineage)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// The conversation generation of a chat counts the ends that started it over, under the trimmed surface label and session key the end
// wrote, and only those: a compression and a new session in a window move nothing. An empty part and a chat that never reset read 0
// (upstream latest_conversation_boundary)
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
			t.Fatalf("the generation of %q %q reads %d (%v), want %d", source, key, got, err, want)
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

// A replay of one session reads the active rows for the model, every row for the view of every row, and one row for each message for the
// display, which leaves out a message whose newest row was taken back. A reply that is only a bare tool marker beside its tool calls reads
// with no text and no version, and its stored row keeps the marker (upstream get_messages_as_conversation, _strip_stale_tool_call_markers)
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
		t.Errorf("the model replay reads %v, want the active rows %v", got, live)
	}
	if got := rowIDList(conversationOf(t, st, id, sessions.All, false)); !slices.Equal(got, append(slices.Clone(live), takenBack.GetId())) {
		t.Errorf("the replay of every row reads %v", got)
	}
	shownList := conversationOf(t, st, id, sessions.Display, false)
	if got, want := messageUIDList(shownList), messageUIDList([]*sessionsv1.Message{ask, call, result, marker, saved}); !slices.Equal(got, want) {
		t.Errorf("the display replay shows %v, want %v without the reply whose newest row was taken back", got, want)
	}
	blank := messageWithUID(model, marker.GetUid())
	if blank.GetText() != "" || blank.GetVersion() != "" || len(blank.GetToolCalls()) != 1 {
		t.Errorf("the bare marker reads as %q with version %q and %d calls", blank.GetText(), blank.GetVersion(), len(blank.GetToolCalls()))
	}
	stored, err := st.Messages(ctx, id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	if kept := messageWithUID(stored, marker.GetUid()); kept.GetText() != " [memory] " || kept.GetVersion() == "" {
		t.Errorf("the stored marker row reads %q with version %q, want it kept", kept.GetText(), kept.GetVersion())
	}
	if got := conversationOf(t, st, "20260101_000000_nobody", sessions.Display, true); len(got) != 0 {
		t.Errorf("a session the store does not have reads %v", got)
	}
}

// A replay with the lineage reads the resume lineage root first. The display shows each message once across the segments, the newest row
// at the place the message first took, and hides a message whose newest row in any segment was taken back. The model replay reads a
// carried message only as its copy in the later segment. The earlier segment's own lineage is itself alone, and a resume reads both
// replays from one view, each equal to its own read (upstream get_resume_conversations, _dedupe_display_generations with drop_removed)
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
		t.Fatalf("the lineage display shows %v, want %v", got, want)
	}
	if shownReply := messageWithUID(display, reply1.GetUid()); shownReply.GetId() != carried.GetId() {
		t.Errorf("the carried reply shows row %d, want the later segment's copy %d", shownReply.GetId(), carried.GetId())
	}
	if got, want := messageUIDList(conversationOf(t, st, child, sessions.Display, false)),
		messageUIDList([]*sessionsv1.Message{summary, reply1, ask2, reply2}); !slices.Equal(got, want) {
		t.Errorf("the later segment alone shows %v, want %v", got, want)
	}
	modelLineage := conversationOf(t, st, child, sessions.Model, true)
	if got, want := rowIDList(modelLineage), []int64{ask1.GetId(), summary.GetId(), carried.GetId(), ask2.GetId(), reply2.GetId()}; !slices.Equal(got,
		want) {
		t.Errorf("the model replay of the lineage reads %v, want %v", got, want)
	}
	if got := rowIDList(conversationOf(t, st, parent, sessions.Display, true)); !slices.Equal(got, []int64{ask1.GetId(), reply1.GetId()}) {
		t.Errorf("the earlier segment's lineage display reads %v", got)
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
			t.Fatalf("the resume's %s reads %v, want %v", pair.name, rowIDList(pair.got), rowIDList(pair.want))
		}
		for i := range pair.want {
			if !proto.Equal(pair.got[i], pair.want[i]) {
				t.Errorf("the resume's %s message %d reads %v, want %v", pair.name, i, pair.got[i], pair.want[i])
			}
		}
	}
	// Taking back the later segment's copy hides the message across the lineage, though the earlier segment's row is live
	exec(`UPDATE messages SET active = 0, compacted = 0 WHERE id IN (?, ?)`, carried.GetId(), reply2.GetId())
	if got, want := messageUIDList(conversationOf(t, st, child, sessions.Display, true)),
		messageUIDList([]*sessionsv1.Message{ask1, summary, ask2}); !slices.Equal(got, want) {
		t.Errorf("after the take-backs the lineage display shows %v, want %v", got, want)
	}
}

// A resume hands the model its history with the role order mended: two user rows stored one after the other read as one user message that
// stands for both rows, with no version, as the store holds no row with that text. The display, the model's own replay and the stored rows
// keep both messages (upstream get_resume_conversations reads the model's history with repair_alternation)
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
		t.Fatalf("the resume hands the model %v", model)
	}
	if !slices.Contains(model[0].GetAbsorbedIds(), second.GetId()) {
		t.Errorf("the mended user message stands for the rows %v, want the second row %d among them", model[0].GetAbsorbedIds(), second.GetId())
	}
	want := []int64{first.GetId(), second.GetId(), reply.GetId()}
	if got := rowIDList(display); !slices.Equal(got, want) {
		t.Errorf("the resume's display reads %v, want %v", got, want)
	}
	if got := rowIDList(conversationOf(t, st, id, sessions.Model, false)); !slices.Equal(got, want) {
		t.Errorf("the model replay reads %v, want the stored rows %v", got, want)
	}
	if got := rowsTexts(rowsAll(t, st, id)); !slices.Equal(got, []string{"first", "second", "reply"}) {
		t.Errorf("the session stores %v", got)
	}
}

// A replay reads each user and assistant message the way a load reads it: recalled memory that a model echoed into its reply, as a fenced
// block, as the note that opens one in either wording or as a fence tag left on its own, is left out, and so are the spaces around the
// text. Such a message loses its version, its stored row keeps the text, and a tool result reads as stored. A replacement that repeats the
// rows as a replay reads them keeps every row in place (upstream test_get_messages_as_conversation_strips_leaked_memory_context,
// _loaded_view_content)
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
		t.Fatalf("the model replay reads %q, want %q", got, want)
	}
	for i, m := range model {
		if changed := i < len(model)-1; changed != (m.GetVersion() == "") || !changed && m.GetVersion() != list[i].GetVersion() {
			t.Errorf("message %d reads with the version %q", i, m.GetVersion())
		}
	}
	if got := rowsTexts(rowsAll(t, st, id)); !slices.Equal(got, rowsTexts(list)) {
		t.Errorf("the session stores %q, want the texts as appended", got)
	}
	if got := rowsTexts(conversationOf(t, st, id, sessions.Display, false)); !slices.Equal(got, want) {
		t.Errorf("the display replay reads %q, want %q", got, want)
	}
	if err := st.Replace(ctx, id, sessions.ReplaceArchive, false, model); err != nil {
		t.Fatal(err)
	}
	if ids, err := st.ActiveIDs(ctx, id); err != nil || !slices.Equal(ids, rowIDList(list)) {
		t.Errorf("the replacement that repeats the replay left the active rows %v (%v), want %v", ids, err, rowIDList(list))
	}
}

// The fingerprint of a replay moves on an append, an edit in place, a rewound row, a reaction and a told reaction, and never comes back to
// a value it had. With the lineage it reads every segment, root first, and moves with a write to an earlier segment that the session's own
// fingerprint does not see. A session the store does not have reads as itself with nothing (upstream conversation_revision)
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
		t.Fatalf("the first fingerprint is %+v", first)
	}
	seen := map[string]bool{markOf(t, st, id, false): true}
	moved := func(step string) {
		t.Helper()
		mark := markOf(t, st, id, false)
		if seen[mark] {
			t.Fatalf("after %s the fingerprint %s came back", step, mark)
		}
		seen[mark] = true
	}
	more := plainMessage(sessionsv1.Role_ROLE_USER, "more")
	if err := st.Append(ctx, id, more); err != nil {
		t.Fatal(err)
	}
	moved("an append")
	exec(`UPDATE messages SET content = 'ask, expanded' WHERE id = ?`, ask.GetId())
	moved("an edit in place")
	exec(`UPDATE messages SET active = 0 WHERE id = ?`, more.GetId())
	moved("a rewound row")
	if _, ok, err := st.React(ctx, id, reply.GetId(), "👍", "user"); err != nil || !ok {
		t.Fatalf("the reaction gives %v, %v", ok, err)
	}
	moved("a reaction")
	if _, err := st.UnseenReactions(ctx, id, "user"); err != nil {
		t.Fatal(err)
	}
	moved("telling the reaction")
	if _, ok, err := st.React(ctx, id, reply.GetId(), "👍", "user"); err != nil || !ok {
		t.Fatalf("taking the reaction back gives %v, %v", ok, err)
	}
	moved("taking the reaction back")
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
		t.Fatalf("the lineage fingerprint is %+v, want both segments with the three active rows", lineage)
	}
	own, lined := markOf(t, st, child, false), markOf(t, st, child, true)
	exec(`UPDATE messages SET content = 'reply, edited' WHERE id = ?`, reply.GetId())
	if markOf(t, st, child, false) != own || markOf(t, st, child, true) == lined {
		t.Errorf("an edit of the earlier segment moved the session's own fingerprint or left the lineage fingerprint at %s", lined)
	}
	missing, err := st.ConversationMark(ctx, "20260101_000000_nobody", true)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(missing.Lineage, []string{"20260101_000000_nobody"}) || missing.Active != 0 || missing.Last != 0 || missing.Revision != 0 {
		t.Errorf("a session the store does not have reads %+v", missing)
	}
}

// The resume guard counts what a resume would load: the shown messages of the lineage, or with tip the active rows of the session, which
// a model-only copy adds to and a take-back across the lineage takes from. Within the limit it returns the count, above it it fails with
// the whole count and the scope it counted, a limit of 0 counts nothing and a negative limit is refused (upstream assert_resume_safe and
// test_transcript_reads.py, the scope of each refusal)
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
			t.Fatalf("the resume size within %d (tip %v) is %d (%v), want %d", limit, tip, got, err, want)
		}
		if !tip && limit > want {
			if shownList := conversationOf(t, st, child, sessions.Display, true); int64(len(shownList)) != want {
				t.Fatalf("the resume size %d differs from the %d messages the lineage display shows", want, len(shownList))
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
			t.Fatalf("the resume size above %d (tip %v) fails with %v counted %q, want a refusal of %d messages %q", limit, tip, err, read, count,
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
		t.Errorf("a negative limit gives %v, want an invalid_params refusal of the limit", err)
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
