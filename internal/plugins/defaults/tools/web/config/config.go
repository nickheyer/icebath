package config

import toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"

const (
	Key              = toolsconfig.Key + ".web"
	ExtractCharLimit = Key + ".extract_char_limit"
	ExtractTimeout   = Key + ".extract_timeout"
	CacheEnabled     = Key + ".cache_enabled"
	CacheExemptHosts = Key + ".cache_exempt_hosts"
	CacheTTLMinutes  = Key + ".cache_ttl_minutes"
	Debug            = Key + ".debug"
)

// Bounds for the extract_char_limit setting and the char_limit tool parameter.
const (
	MinCharLimit = 2000
	MaxCharLimit = 500000
)

// CharLimit is the default per-page character limit.
const CharLimit = 15000
