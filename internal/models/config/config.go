package config

const (
	Key = "models"
	// Where the models.dev registry of model details is read, the public one when empty
	DevURL = Key + ".dev_url"
	// Limits and abilities of models over what icebath knows of them, by provider and then model, _default filling what nothing knows
	Overrides = Key + ".overrides"
)

// Online model catalog: the curated lists the pickers start from
const (
	CatalogKey = Key + ".catalog"
	// Whether the catalog is fetched; the one shipped with icebath stands in when not
	CatalogEnabled = CatalogKey + ".enabled"
	// Address of the catalog
	CatalogURL = CatalogKey + ".url"
	// Minutes a fetched catalog is used before it is fetched again
	CatalogTTL = CatalogKey + ".ttl_minutes"
	// Catalogs of single providers over the main one, by provider and then url
	CatalogProviders = CatalogKey + ".providers"
	// Kinds of provider left out of the model pickers
	CatalogExcluded = CatalogKey + ".excluded_providers"
)

// What a model picked goes through before it takes effect
const (
	GuardsKey = Key + ".guards"
	// Whether a model priced past the limits is confirmed first
	GuardExpensive = GuardsKey + ".expensive"
	// Dollars a million tokens read, and a million written, past which a model counts as expensive
	GuardInput  = GuardsKey + ".expensive_input"
	GuardOutput = GuardsKey + ".expensive_output"
	// What a pick of a model on a tier whose provider may train on what is sent does: one of the Training words
	GuardTraining = GuardsKey + ".training"
	// Runs nobody can ask go ahead on a model on such a tier
	GuardTrainingUnattended = GuardsKey + ".training_unattended"
	// Tokens a session holds from which a switch of its model is confirmed first, 0 for never
	GuardSwitch = GuardsKey + ".switch_tokens"
	// Models a person had the guards stop asking about, each provider:model, or a model alone for every provider
	GuardAccepted = GuardsKey + ".accepted"
)

// What a pick of a model on a data-training tier does
const (
	TrainingAsk    = "ask"
	TrainingRefuse = "refuse"
	TrainingAllow  = "allow"
)

// Limits of Model guards a model is expensive past, in dollars a million tokens, and the tokens a switch is asked about from
const (
	DefaultInputLimit  = 20.0
	DefaultOutputLimit = 100.0
	DefaultSwitch      = 100_000
)

// Catalog shipped with icebath, fetched again from these addresses
const (
	DefaultCatalogURL = "https://icebath.app/api/model-catalog.json"
	// Copy of the same catalog where the repository keeps it, tried when the main address fails
	MirrorCatalogURL  = "https://raw.githubusercontent.com/nickheyer/icebath/main/internal/models/model-catalog.json"
	DefaultCatalogTTL = 20
)

// Names of what an entry of the overrides sets for a model, and the name of the entry for every model of a provider
const (
	OverrideContext   = "context_window"
	OverrideTools     = "supports_tools"
	OverrideVision    = "supports_vision"
	OverrideReasoning = "supports_reasoning"
	OverrideFamily    = "model_family"
	EveryModel        = "_default"
)
