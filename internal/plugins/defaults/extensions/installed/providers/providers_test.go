package providers

import (
	"testing"

	"google.golang.org/protobuf/proto"

	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// A reply the extension gave no message for, or no response at all with its last events, reaches the turn as an assistant message with
// nothing in it, which the turn writes its text, finish and calls on as on any reply. A reply with a message keeps that message
func TestAReplyWithoutAMessageIsAnEmptyAssistantMessage(t *testing.T) {
	c := &client{}
	for name, answered := range map[string]*protocolv1.ProviderResponse{
		"no message":  {FinishReason: "stop", Model: "model-a"},
		"no response": nil,
	} {
		got := c.response(answered)
		if got.Message == nil {
			t.Fatalf("%s: the reply reached the turn with no message", name)
		}
		if got.Message.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || got.Message.GetText() != "" || got.Message.GetReasoning() != "" ||
			len(got.Message.GetToolCalls()) != 0 {
			t.Fatalf("%s: the reply became %v, want an assistant message with nothing in it", name, got.Message)
		}
		if got.FinishReason != answered.GetFinishReason() || got.Model != answered.GetModel() {
			t.Fatalf("%s: finish %q and model %q, want %q and %q", name, got.FinishReason, got.Model, answered.GetFinishReason(),
				answered.GetModel())
		}
		// The turn writes on the message it is handed
		got.Message.Text = "written by the turn"
	}
	kept := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "hello"}
	if got := c.response(&protocolv1.ProviderResponse{Message: kept, FinishReason: "stop"}); !proto.Equal(got.Message, kept) {
		t.Fatalf("a reply with a message became %v, want %v", got.Message, kept)
	}
}
