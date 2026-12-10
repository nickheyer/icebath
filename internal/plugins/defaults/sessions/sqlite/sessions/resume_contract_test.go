package sessions

import (
	"errors"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The replay gives the model each active row with what the row stores beside its text, as stored: the text a user row sent the model, its
// platform id, the reasoning and finish reason of a reply and the tool of a result, each row with its id and version (upstream
// test_read_conversation_projection_policy, the sidecars Icebath stores)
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
		t.Fatalf("the replay reads %v, %v", replay, err)
	}
	for i, m := range []*sessionsv1.Message{ask, reply, result} {
		if replay[i].GetId() != m.GetId() || replay[i].GetVersion() == "" || replay[i].GetText() != m.GetText() {
			t.Errorf("message %d replays as row %d with the version %q and the text %q", i, replay[i].GetId(), replay[i].GetVersion(), replay[i].GetText())
		}
	}
	if got := replay[0]; got.GetSent() != "first ask [exact api bytes]" || got.GetPlatformId() != "tg-1" {
		t.Errorf("the ask replays with the sent text %q and the platform id %q", got.GetSent(), got.GetPlatformId())
	}
	if got := replay[1]; got.GetReasoning() != "why" || got.GetFinishReason() != "stop" || len(got.GetToolCalls()) != 1 ||
		got.GetToolCalls()[0].GetUid() == "" {
		t.Errorf("the reply replays with the reasoning %q, the finish reason %q and the calls %v", got.GetReasoning(), got.GetFinishReason(),
			got.GetToolCalls())
	}
	if got := replay[2]; got.GetToolName() != "terminal" || got.GetToolCallId() != "call-x-0" || got.GetToolCallUid() != replay[1].GetToolCalls()[0].GetUid() {
		t.Errorf("the result replays with the tool %q, the call %q and the call uid %q", got.GetToolName(), got.GetToolCallId(), got.GetToolCallUid())
	}
}

// The conversation generation of a chat moves once with each end that starts the chat over: an end of a session that ended already moves
// nothing, a chat of another surface or without a key reads 0, and the generation never goes back when the sessions are deleted. A
// delete moves it once for each session it removes, the way upstream's authority delete does it (_runtime_retirement.py
// delete_in_transaction); upstream's repository delete, which test_latest_conversation_boundary_is_the_peer_generation runs, moves it
// not at all (upstream test_latest_conversation_boundary_is_the_peer_generation and
// test_latest_conversation_boundary_reads_the_counter_the_end_transition_advances)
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
			t.Fatalf("the generation of %q %q reads %d (%v), want %d", source, key, got, err, want)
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
	// A delete walk that reaches the other session too removes it with the first, and the second delete then finds nothing to remove
	for _, id := range []string{first, second} {
		if _, err := st.Delete(ctx, id); err != nil && !errors.Is(err, sessions.ErrNotFound) {
			t.Fatal(err)
		}
	}
	generation("telegram", "chat-1", 4)
}
