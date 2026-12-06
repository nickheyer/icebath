package agent

import (
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

type primary struct{}

// Declares the settings new sessions take their provider and model from, those of the effort models think with and the model shortcuts,
// which are the agent's, so other features follow them without naming them
func registerProvider(registry *provider.Registry) {
	registry.Register(primary{})
}

// Kinds of provider it gives: none, it only owns the model of new sessions
func (primary) Specs() []provider.Spec {
	return nil
}

func (primary) Primary() (string, string) {
	return agentconfig.Provider, agentconfig.Model
}

// Declares the settings of the effort the profile's model thinks with and of the efforts by model, which are the agent's, so a helper task
// with no effort of its own follows them without naming them
func (primary) EffortKeys() (string, string) {
	return agentconfig.ReasoningEffort, agentconfig.ReasoningOverrides
}

// Declares the table of model shortcuts, which is the agent's, so every route that names a model may name a shortcut
func (primary) ShortcutsKey() string {
	return agentconfig.Aliases
}
