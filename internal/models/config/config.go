package config

const (
	Key = "models"
	// DevEnabled and DevURL control whether and where models.dev is fetched.
	DevEnabled = Key + ".dev_enabled"
	DevURL     = Key + ".dev_url"
	// KeptFor sets how many minutes fetched model lists stay cached.
	KeptFor = Key + ".kept_for_minutes"
	// Overrides configures per-provider and per-model capability and limit overrides, with _default entries as fallbacks.
	Overrides = Key + ".overrides"
	// CatalogURL is the address of a model catalog that curates provider model lists.
	CatalogURL = Key + ".catalog_url"
)

// CatalogVersion is the newest model catalog schema version understood.
const CatalogVersion = 1

// Model guard settings evaluated before a model selection takes effect.
const (
	GuardsKey = Key + ".guards"
	// GuardExpensive enables confirmation for models exceeding price limits.
	GuardExpensive = GuardsKey + ".expensive"
	// GuardInput and GuardOutput set per-million-token USD thresholds for expensive-model warnings.
	GuardInput  = GuardsKey + ".expensive_input"
	GuardOutput = GuardsKey + ".expensive_output"
	// GuardDeprecated enables confirmation for deprecated models.
	GuardDeprecated = GuardsKey + ".deprecated"
	// GuardTraining enables confirmation for models whose vendor may train on prompts and responses.
	GuardTraining = GuardsKey + ".training"
	// GuardTrainingUnattended lets unattended runs use data-training models after logging the warning.
	GuardTrainingUnattended = GuardsKey + ".training_unattended"
	// GuardSwitch sets the session token threshold for model-switch confirmation (0 disables).
	GuardSwitch = GuardsKey + ".switch_tokens"
	// GuardAccepted lists approved models as provider:model entries (or bare model IDs for all providers).
	GuardAccepted = GuardsKey + ".accepted"
)

// Default model guard thresholds.
const (
	DefaultInputLimit  = 20.0
	DefaultOutputLimit = 100.0
	DefaultSwitch      = 100_000
)

// DefaultDevURL is the public models.dev registry.
const DefaultDevURL = "https://models.dev/api.json"

// DefaultKeptFor is the default cache TTL in minutes.
const DefaultKeptFor = 4 * 60

// Override entry field keys and the _default fallback key.
const (
	OverrideContext   = "context_window"
	OverrideTools     = "supports_tools"
	OverrideVision    = "supports_vision"
	OverrideReasoning = "supports_reasoning"
	OverrideCaching   = "prompt_caching"
	OverrideAnswer    = "answer_in_reasoning"
	OverrideDeveloper = "developer_instructions"
	OverrideStopCut   = "reports_cut_as_stop"
	// Request-shaping override fields.
	OverrideCapField    = "max_tokens_param"
	OverrideSystemRole  = "system_role"
	OverrideCacheKey    = "prompt_cache_key"
	OverrideStreamUsage = "stream_usage"
	OverrideUnsupported = "unsupported_params"
	EveryModel          = "_default"
)

// Allowed values for OverrideCapField and OverrideSystemRole.
const (
	CapTokens     = "max_tokens"
	CapCompletion = "max_completion_tokens"
	RoleSystem    = "system"
	RoleDeveloper = "developer"
)
