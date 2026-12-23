package config

import webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"

const (
	Key             = webconfig.Key + ".xai"
	Model           = Key + ".model"
	Timeout         = Key + ".timeout"
	AllowedDomains  = Key + ".allowed_domains"
	ExcludedDomains = Key + ".excluded_domains"
)

// Lender is the provider kind whose credential xAI web search borrows.
const Lender = "xai"
