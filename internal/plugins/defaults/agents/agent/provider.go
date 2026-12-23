package agent

import (
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

type primary struct{}

// registerProvider exposes the agent's default provider, model, reasoning effort, and alias config keys.
func registerProvider(registry *provider.Registry) {
	registry.Register(primary{})
}

// Specs returns nil because the agent only supplies default session model settings.
func (primary) Specs() []provider.Spec {
	return nil
}

func (primary) Primary() (string, string) {
	return agentconfig.Provider, agentconfig.Model
}

// EffortKeys returns the default and per-model reasoning effort config keys.
func (primary) EffortKeys() (string, string) {
	return agentconfig.ReasoningEffort, agentconfig.ReasoningOverrides
}

// ShortcutsKey returns the config key for the model alias table.
func (primary) ShortcutsKey() string {
	return agentconfig.Aliases
}
