package config

import webconfig "github.com/nickheyer/icebath/v2/internal/web/config"

const (
	Key             = webconfig.Key + ".xai"
	Model           = Key + ".model"
	Timeout         = Key + ".timeout"
	AllowedDomains  = Key + ".allowed_domains"
	ExcludedDomains = Key + ".excluded_domains"
)
