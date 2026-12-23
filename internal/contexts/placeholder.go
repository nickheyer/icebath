package contexts

import (
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// NoOutput is a structured placeholder sent to the model when an assistant or user message has no content.
const NoOutput = "[interrupt: no assistant output for this turn]"

// Payload reports whether m has any provider-visible content (text, media, tool calls, reasoning, or provider carriers).
func Payload(m *sessionsv1.Message) bool {
	if strings.TrimSpace(Text(m)) != "" || len(m.GetMedia()) > 0 || len(m.GetToolCalls()) > 0 || strings.TrimSpace(m.GetReasoning()) != "" {
		return true
	}
	for _, data := range m.GetCarriers() {
		if len(data) > 0 {
			return true
		}
	}
	return false
}

// Interrupt constructs a hidden interrupted assistant reply using NoOutput.
func Interrupt() *sessionsv1.Message {
	return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Sent: NoOutput, Display: "hidden", FinishReason: sessions.StatusInterrupted}
}

// Heal replaces empty non-trailing user/assistant messages with NoOutput copies and returns the updated slice and replacement count.
// Returns the input slice unchanged if no messages needed healing.
func Heal(messages []*sessionsv1.Message) ([]*sessionsv1.Message, int) {
	if len(messages) < 2 {
		return messages, 0
	}
	var out []*sessionsv1.Message
	healed := 0
	for i, m := range messages[:len(messages)-1] {
		if role := m.GetRole(); role != sessionsv1.Role_ROLE_USER && role != sessionsv1.Role_ROLE_ASSISTANT || Payload(m) {
			continue
		}
		if out == nil {
			out = slices.Clone(messages)
		}
		filled := Copy(m)
		filled.Text, filled.Sent = NoOutput, ""
		out[i] = filled
		healed++
	}
	if healed == 0 {
		return messages, 0
	}
	return out, healed
}
