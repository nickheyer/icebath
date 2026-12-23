package sessions

import (
	"errors"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Conversation replays active rows with all stored sidecar fields intact (Sent, PlatformId, Reasoning, FinishReason, ToolCalls, ToolCallUid).
func TestConversationReplaysWhatTheRowsStore(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	ask := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "first ask", Sent: "first ask [exact api bytes]", PlatformId: "tg-1"}
	reply := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "final", Reasoning: "why", FinishReason: "stop",
		ToolCalls: messagesContractCalls(1, "x")}
	result := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "answer", ToolName: "terminal", ToolCallId: "call-x-0"}
	st, id := pruneOwned(t, ask, reply, result)
	replay, err := st.Conversation(ctx, id, sessions.Model, false)
	if err != nil || len(replay) != 3 {
		t.Fatalf("Conversation failed: %v, %v", replay, err)
	}
	for i, m := range []*sessionsv1.Message{ask, reply, result} {
		if replay[i].GetId() != m.GetId() || replay[i].GetVersion() == "" || replay[i].GetText() != m.GetText() {
			t.Errorf("message %d = row %d version=%q text=%q", i, replay[i].GetId(), replay[i].GetVersion(), replay[i].GetText())
		}
	}
	if got := replay[0]; got.GetSent() != "first ask [exact api bytes]" || got.GetPlatformId() != "tg-1" {
		t.Errorf("ask sidecars = sent=%q platform_id=%q", got.GetSent(), got.GetPlatformId())
	}
	if got := replay[1]; got.GetReasoning() != "why" || got.GetFinishReason() != "stop" || len(got.GetToolCalls()) != 1 ||
		got.GetToolCalls()[0].GetUid() == "" {
		t.Errorf("reply sidecars = reasoning=%q finish_reason=%q calls=%v", got.GetReasoning(), got.GetFinishReason(),
			got.GetToolCalls())
	}
	if got := replay[2]; got.GetToolName() != "terminal" || got.GetToolCallId() != "call-x-0" || got.GetToolCallUid() != replay[1].GetToolCalls()[0].GetUid() {
		t.Errorf("result sidecars = tool=%q call_id=%q call_uid=%q", got.GetToolName(), got.GetToolCallId(), got.GetToolCallUid())
	}
}

// ConversationGeneration increments once per session end or delete and ignores already-ended sessions and missing keys.
func TestConversationGenerationFollowsTheEndsOfAChat(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := pruneOwned(t)
	exec := storeExec(t, st)
	chat := func() string {
		id := ownedTestSession(t, st)
		exec(`UPDATE sessions SET surface = 'telegram', session_key = 'chat-1' WHERE id = ?`, id)
		return id
	}
	generation := func(source, key string, want int64) {
		t.Helper()
		if got, err := st.ConversationGeneration(ctx, source, key); err != nil || got != want {
			t.Fatalf("ConversationGeneration(%q, %q) = %d (%v), want %d", source, key, got, err, want)
		}
	}
	first, second := chat(), chat()
	generation("telegram", "chat-1", 0)
	if err := st.End(ctx, first, sessions.EndReset); err != nil {
		t.Fatal(err)
	}
	generation("telegram", "chat-1", 1)
	if err := st.End(ctx, first, sessions.EndIdle); err != nil {
		t.Fatal(err)
	}
	generation("telegram", "chat-1", 1)
	if err := st.End(ctx, second, sessions.EndIdle); err != nil {
		t.Fatal(err)
	}
	generation("telegram", "chat-1", 2)
	generation("api", "chat-1", 0)
	generation("telegram", "", 0)
	// First delete removes both linked sessions; second delete receives ErrNotFound.
	for _, id := range []string{first, second} {
		if _, err := st.Delete(ctx, id); err != nil && !errors.Is(err, sessions.ErrNotFound) {
			t.Fatal(err)
		}
	}
	generation("telegram", "chat-1", 4)
}
