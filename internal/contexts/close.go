package contexts

import (
	"strings"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Close returns the reply that closes messages whose interrupted end is a tool result, so the next user message never follows a tool
// result: the hidden Interrupt for no text or NoOutput, otherwise the text trimmed, visible. stopped marks it interrupted. nil when the
// messages end on anything else
func Close(messages []*sessionsv1.Message, text string, stopped bool) *sessionsv1.Message {
	if len(messages) == 0 || messages[len(messages)-1].GetRole() != sessionsv1.Role_ROLE_TOOL {
		return nil
	}
	reply := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: strings.TrimSpace(text)}
	if reply.Text == "" || reply.Text == NoOutput {
		reply = Interrupt()
	}
	reply.FinishReason = ""
	if stopped {
		reply.FinishReason = sessions.StatusInterrupted
	}
	return reply
}
