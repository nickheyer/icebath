package config

import delegationconfig "github.com/lotekrelay/icebath/v2/internal/delegation/config"

// SessionKeys returns setting keys pinned per session when it first runs (provider account pinning lives under the provider's key).
func SessionKeys() []string {
	return []string{Provider, Model, ReasoningEffort, ServiceTier, MixtureActive, BusyInputMode, Personality, Fallbacks, delegationconfig.Backend}
}
