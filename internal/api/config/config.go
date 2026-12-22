package config

const (
	Key = "api"
	// Enable the HTTP API for this profile.
	Enabled = Key + ".enabled"
	// Allowed CORS origins for browser requests, or "*" for any origin.
	CORSOrigins = Key + ".cors_origins"
	// Display model name for the agent in API model lists. It defaults to the profile name, or DefaultModelName for the default profile.
	ModelName = Key + ".model_name"
	// Configured model aliases mapped to provider, model, effort, and speed overrides.
	ModelRoutes = Key + ".model_routes"
	// Allow clients to request any configured provider model directly.
	DirectModels = Key + ".direct_model_requests"
	// Emit tool progress events in streamed API replies.
	ToolProgress = Key + ".tool_progress_events"
	// Maximum concurrent API requests per profile, or 0 for unlimited.
	MaxRuns = Key + ".max_concurrent_runs"
	// Maximum characters retained per tool result in API responses, or 0 for unlimited.
	ToolOutputLimit = Key + ".history_tool_output_max_chars"
	// Maximum Responses API results retained for follow-up requests.
	StoredResponses = Key + ".max_stored_responses"
)

// Model route field keys.
const (
	RouteProvider = "provider"
	RouteModel    = "model"
	RouteEffort   = "reasoning_effort"
	RouteSpeed    = "speed"
)

// DefaultModelName is the fallback agent model ID when neither ModelName nor a non-default profile name is set.
const DefaultModelName = "icebath-agent"
