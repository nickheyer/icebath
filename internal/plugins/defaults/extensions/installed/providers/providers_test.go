package providers

import (
	"testing"

	"google.golang.org/protobuf/proto"

	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// TestAReplyWithoutAMessageIsAnEmptyAssistantMessage verifies that responses without a message produce an empty assistant message while existing messages are preserved.
func TestAReplyWithoutAMessageIsAnEmptyAssistantMessage(t *testing.T) {
	c := &client{}
	for name, answered := range map[string]*protocolv1.ProviderResponse{
		"no message":  {FinishReason: "stop", Model: "model-a"},
		"no response": nil,
	} {
		got := c.response(answered)
		if got.Message == nil {
			t.Fatalf("%s: response has nil message", name)
		}
		if got.Message.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || got.Message.GetText() != "" || got.Message.GetReasoning() != "" ||
			len(got.Message.GetToolCalls()) != 0 {
			t.Fatalf("%s: got message %v, want empty assistant message", name, got.Message)
		}
		if got.FinishReason != answered.GetFinishReason() || got.Model != answered.GetModel() {
			t.Fatalf("%s: finish %q and model %q, want %q and %q", name, got.FinishReason, got.Model, answered.GetFinishReason(),
				answered.GetModel())
		}
		// Downstream callers mutate the returned message.
		got.Message.Text = "written by the turn"
	}
	kept := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "hello"}
	if got := c.response(&protocolv1.ProviderResponse{Message: kept, FinishReason: "stop"}); !proto.Equal(got.Message, kept) {
		t.Fatalf("got message %v, want %v", got.Message, kept)
	}
}
