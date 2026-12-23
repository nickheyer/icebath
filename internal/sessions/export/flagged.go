package export

import (
	guard "github.com/lotekrelay/icebath/v2/internal/prompt"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// flagged returns prompt-injection warnings and any provider refusal notice for m.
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
