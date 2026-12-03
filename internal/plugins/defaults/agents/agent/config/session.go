package config

// Keys a session holds of its own, fixed when it first runs: what it runs on and how it answers. The account choice of the provider it runs
// on is fixed with them, under the provider's own key
func SessionKeys() []string {
	return []string{Provider, Model, ReasoningEffort, ServiceTier, MixtureActive, BusyInputMode, Personality, Fallbacks}
}
