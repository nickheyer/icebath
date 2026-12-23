package contexts

import (
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Close returns an assistant closing message when messages end with a tool result, preventing a subsequent user turn from directly following a tool message.
// It returns Interrupt for empty or NoOutput text, or a trimmed visible reply otherwise; returns nil when the last message is not a tool result.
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
