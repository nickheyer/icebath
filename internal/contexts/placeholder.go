package contexts

import (
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Text the model reads in place of a message that holds nothing: a label, never prose, which the model would repeat word for word
const NoOutput = "[interrupt: no assistant output for this turn]"

// Whether a message carries anything a provider counts as content: text, a picture, a tool call, reasoning or the provider's own record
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

// Hidden reply of a call that was interrupted before it produced anything, which the model reads as NoOutput
func Interrupt() *sessionsv1.Message {
	return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Sent: NoOutput, Display: "hidden", FinishReason: sessions.StatusInterrupted}
}

// Messages of a request with each user message and reply but the last that has no Payload copied with NoOutput as its text, and how many.
// The input itself when none was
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
