package config

import delegationconfig "github.com/nickheyer/icebath/v2/internal/delegation/config"

// Keys a session holds of its own, fixed when it first runs: what it runs on, how it answers and where its subagents run. The account
// choice of the provider it runs on is fixed with them, under the provider's own key
func SessionKeys() []string {
	return []string{Provider, Model, ReasoningEffort, ServiceTier, MixtureActive, BusyInputMode, Personality, Fallbacks, delegationconfig.Backend}
}
