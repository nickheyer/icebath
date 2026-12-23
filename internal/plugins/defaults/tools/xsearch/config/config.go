package config

import toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"

const (
	Key             = toolsconfig.Key + ".x_search"
	Model           = Key + ".model"
	ReasoningEffort = Key + ".reasoning_effort"
	Retries         = Key + ".retries"
	TimeoutSeconds  = Key + ".timeout_seconds"
)

// Lender is the provider kind whose credential X search borrows.
const Lender = "xai"
