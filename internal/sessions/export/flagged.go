package export

import (
	guard "github.com/nickheyer/icebath/v2/internal/prompt"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Notices of what the scanner of injected instructions found in a tool result, as the session's window shows them beside it, and the notice of a
// message the provider refused. The host of the prompt is imported as the guard, since this package has a prompt of its own: one the user sent
func flagged(m *sessionsv1.Message) []string {
	var notices []string
	for _, injection := range m.GetInjections() {
		notices = append(notices, guard.Found{From: injection.GetFrom(), Threats: injection.GetThreats(), Did: injection.GetDid()}.Notice())
	}
	if refused := m.GetRefused(); refused != "" {
		notices = append(notices, refused)
	}
	return notices
}
