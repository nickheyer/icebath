package provider

import (
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

type primary struct{}

// Declares the settings new chats take their provider and model from, and those of the effort models think with, which are the agent's,
// so a feature that makes a model the one of new chats writes them, and a helper task follows the efforts, without naming them
func Register(registry *provider.Registry) {
	registry.Register(primary{})
}

// Kinds of provider it gives: none, it only owns the model of new chats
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
