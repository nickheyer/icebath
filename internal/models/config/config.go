package config

const (
	Key = "models"
	// DevEnabled and DevURL set whether and where models.dev is fetched.
	DevEnabled = Key + ".dev_enabled"
	DevURL     = Key + ".dev_url"
	// KeptFor is how many minutes every fetched model list is used.
	KeptFor = Key + ".kept_for_minutes"
	// Overrides sets the limits and abilities of models over what the sources state, by provider and then model: a provider's _default
	// for every model of it, and the _default at the top for a model that no source knows.
	Overrides = Key + ".overrides"
)

// The settings of the checks a picked model goes through before it takes effect.
const (
	GuardsKey = Key + ".guards"
	// GuardExpensive sets whether a model priced past the limits is confirmed first.
	GuardExpensive = GuardsKey + ".expensive"
	// GuardInput and GuardOutput are the dollars for a million tokens read, and a million written, past which a model counts as expensive.
	GuardInput  = GuardsKey + ".expensive_input"
	GuardOutput = GuardsKey + ".expensive_output"
	// GuardDeprecated sets whether a model its provider's listing or models.dev marks as deprecated is confirmed first.
	GuardDeprecated = GuardsKey + ".deprecated"
	// GuardSwitch is the token count of a session from which a switch of its model is confirmed first. 0 never confirms.
	GuardSwitch = GuardsKey + ".switch_tokens"
	// GuardAccepted lists the models the user had the guards stop asking about, each provider:model, or a model only for every provider.
	GuardAccepted = GuardsKey + ".accepted"
)

// The Model guards defaults: the prices in dollars for a million tokens past which a model is expensive, and the token count from which a
// switch is confirmed.
const (
	DefaultInputLimit  = 20.0
	DefaultOutputLimit = 100.0
	DefaultSwitch      = 100_000
)

// DefaultDevURL is the public models.dev registry.
const DefaultDevURL = "https://models.dev/api.json"

// DefaultKeptFor is KeptFor's default in minutes.
const DefaultKeptFor = 4 * 60

// The fields an entry of the overrides sets for a model, and the name of the entry for every model of a provider.
const (
	OverrideContext   = "context_window"
	OverrideTools     = "supports_tools"
	OverrideVision    = "supports_vision"
	OverrideReasoning = "supports_reasoning"
	OverrideCaching   = "prompt_caching"
	OverrideAnswer    = "answer_in_reasoning"
	OverrideDeveloper = "developer_instructions"
	OverrideStopCut   = "reports_cut_as_stop"
	// The request shape: the output cap's field, the leading system message's role, the prompt cache key, the usage of a stream, and
	// the request parameters left out
	OverrideCapField    = "max_tokens_param"
	OverrideSystemRole  = "system_role"
	OverrideCacheKey    = "prompt_cache_key"
	OverrideStreamUsage = "stream_usage"
	OverrideUnsupported = "unsupported_params"
	EveryModel          = "_default"
)

// The values OverrideCapField and OverrideSystemRole take.
const (
	CapTokens     = "max_tokens"
	CapCompletion = "max_completion_tokens"
	RoleSystem    = "system"
	RoleDeveloper = "developer"
)
