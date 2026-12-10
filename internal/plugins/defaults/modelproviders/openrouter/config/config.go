package config

const (
	Name    = "openrouter"
	Title   = "OpenRouter"
	BaseURL = "https://openrouter.ai/api/v1"
)

const (
	APIKeyEnv  = "OPENROUTER_API_KEY"
	BaseURLEnv = "OPENROUTER_BASE_URL"
	ModelsURL  = "https://openrouter.ai/api/v1/models"
)

// Provider setting keys under the openrouter profile section.
const (
	// Routing configures upstream provider routing rules (only, ignore, order, sort, require_parameters, data_collection, and per-model overrides).
	Routing = "routing"
	// MinCodingScore sets the minimum coding score threshold for Pareto router models.
	MinCodingScore = "min_coding_score"
	// Response caching toggle and TTL (in seconds) for identical OpenRouter requests.
	ResponseCache    = "response_cache"
	ResponseCacheTTL = "response_cache_ttl"
)
