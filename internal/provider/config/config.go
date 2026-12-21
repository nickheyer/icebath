package config

import (
	"slices"
	"time"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	promptconfig "github.com/nickheyer/icebath/v2/internal/prompt/config"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
)

// Key is the config key holding configured providers.
const Key = "providers"

// NoModels is a sentinel entry in Models that hides all models while preserving the remaining entries.
const NoModels = "@none"

// Setting keys under each provider entry.
const (
	// Provider kind (Spec name).
	Type         = "type"
	Title        = "title"
	BaseURL      = "base_url"
	DefaultModel = "default_model"
	// Offered model IDs: all when empty, listed models when non-empty, or empty when NoModels is present.
	Models = "models"
	// Active account key or selection strategy.
	Account = "account"
	// Map of configured accounts under their keys.
	Accounts = "accounts"
	// Account API key field.
	APIKeyField = "api_key"
	// models.dev catalog provider ID used for metadata on custom endpoints.
	CatalogProvider = "catalog_provider"
	// Policy when the active account reaches its limit.
	OnExhausted = "on_exhausted"
	// Excluded environment variable and external program credential sources.
	Ignored = "ignored"
	// Per-request and stream idle timeouts in seconds; 0 inherits transport settings.
	RequestTimeout = "request_timeout_seconds"
	StaleTimeout   = "stale_timeout_seconds"
	// Per-model timeout overrides keyed by model ID.
	ModelTimeouts = "model_timeouts"
	// Timeout fields within a ModelTimeouts entry.
	ModelRequestTimeout = "timeout_seconds"
	ModelStaleTimeout   = "stale_timeout_seconds"
	// Custom CA certificate file path and TLS verification toggle.
	CACert    = "ssl_ca_cert"
	VerifyTLS = "ssl_verify"
	// Additional HTTP headers and URL query parameters sent on every request.
	ExtraHeaders = "extra_headers"
	ExtraQuery   = "extra_query"
	// Header carrying the session ID for sticky routing (empty disables it).
	AffinityHeader = "session_affinity_header"
	// Request API format override (empty uses the kind default).
	APIMode = "api_mode"
	// Executable and arguments for subprocess-backed providers.
	Command = "command"
	Args    = "args"
	// Whether the provider serves requests and model lookups (default true).
	Enabled = "enabled"
	// Additional JSON body fields globally and per model ID.
	ExtraBody   = "extra_body"
	ModelBodies = "model_extra_body"
	// Whether to query the provider for models (default true, or false to use only Models).
	Discover = "discover_models"
	// Address of a model catalog that orders and describes this provider's models, ahead of the profile's catalog address.
	CatalogURL = "catalog_url"
	// Maximum prompt cache TTL for this provider (empty uses the transport setting).
	PromptCacheMaxTTL = "prompt_cache_max_ttl"
	// Parts of the system prompt this provider receives: those its kind accepts when empty, none with promptconfig.None listed.
	PromptParts = "prompt_parts"
	// Header used to send API keys (defaults to bearer unless specified).
	KeyHeader = "key_header"
)

// KeyHeader values controlling which HTTP header carries the API key.
const (
	BearerHeader     = "bearer"
	XAPIKeyHeader    = "x-api-key"
	APIKeyHeader     = "api-key"
	GoogAPIKeyHeader = "x-goog-api-key"
)

// Account selection strategies when no single account is pinned.
const (
	Sequential = "@sequential"
	Rotation   = "@rotate"
	RoundRobin = "@round_robin"
	Random     = "@random"
)

// Policies when a pinned account reaches its limit.
const (
	Fail   = "fail"
	Rotate = "rotate"
)

// Field keys stored under each account entry.
const (
	// Whether the account participates in rotation.
	InRotation = "rotate"
	// Try-order priority (lowest first).
	Priority = "priority"
	// Environment variable supplying the API key.
	KeyEnv = "key_env"
	// Command executed to print a short-lived API key on each request.
	KeyCmd = "key_cmd"
	// Account identity (such as email) preserved across token refreshes.
	Identity = "identity"
	// External program providing local sign-in credentials for this account.
	Program = "program"
	// Extension sign-in identifier, persisted token state, and expiry in Unix ms (0 if unset).
	SignIn        = "sign_in"
	SignInKept    = "sign_in_kept"
	SignInExpires = "sign_in_expires"
)

// providerDomain returns provider domain metadata for the listed ProviderService RPCs.
func providerDomain(rpcs ...string) *config.Domain {
	return &config.Domain{
		Domain:  "providers",
		Service: "icebath.provider.v1.ProviderService",
		RPCs:    rpcs,
		Label:   "Providers",
	}
}

// Rotations returns provider-level settings for account exhaustion and excluded credential sources.
func Rotations() []config.Setting {
	return []config.Setting{
		{Key: OnExhausted, Title: "Account limit", About: "What to do when the active account reaches its limit.", Default: Fail,
			Custom: true, Domain: providerDomain("List", "SetOnExhausted"), Options: config.Options(config.Option{Value: Fail, Title: "Stop"},
				config.Option{Value: Rotate, Title: "Switch", About: "Switch accounts"})},
		{Key: Ignored, Title: "Excluded sources", About: "Exclude these environment variables and programs from credential detection.", Default: []string{},
			Split: config.SplitLines, Internal: true, Custom: true, Domain: providerDomain("List", "SetOutside", "SignOut")},
	}
}

// Kept returns common settings shared by all accounts, plus key variable and command settings when keyed is true.
func Kept(keyed bool) []config.Setting {
	settings := []config.Setting{
		{Key: InRotation, Title: "Rotation", About: "Include this account in automatic account selection.", Default: false, Custom: true,
			Domain: providerDomain("List", "SetTurns")},
		{Key: Program, Title: "Program", About: "Local program that supplies this account's sign-in.", Default: "", Empty: true,
			Internal: true, Custom: true, Domain: providerDomain("List", "Connect", "RemoveAccount")},
		{Key: Priority, Title: "Order", About: "Account priority. Lower values are tried first.", Default: 0, Internal: true,
			Custom: true, Domain: providerDomain("List", "MoveAccount")},
		{Key: SignIn, Title: "Signed in with", About: "Extension used to sign in.", Default: "", Empty: true,
			Internal: true, Custom: true, Domain: providerDomain("List", "Connect", "Renew", "RemoveAccount")},
		{Key: SignInKept, Title: "Sign-in state", About: "Data the extension uses to renew this account.", Default: "",
			Secret: true, Internal: true, Custom: true, Domain: providerDomain("Connect", "Renew", "RemoveAccount")},
		{Key: SignInExpires, Title: "Key expiry", About: "When the extension's key expires.",
			Help: "Unix timestamp in milliseconds.", Default: 0, Empty: true, Least: config.Num(1), Counts: config.Plain, Internal: true, Custom: true,
			Domain: providerDomain("List", "Connect", "Renew")},
		{Key: Identity, Title: "Signed in as", About: "Account identity reported by the service.", Default: "", Empty: true,
			Internal: true, Custom: true, Domain: providerDomain("List", "Status", "Connect", "Renew")},
	}
	if keyed {
		settings = append(settings,
			config.Setting{Key: KeyEnv, Title: "Variable", About: "Environment variable containing the API key.",
				Help: "Overrides the saved key.", Default: "", Custom: true, Domain: providerDomain("List", "Connect", "KeepKey", "RemoveAccount")},
			config.Setting{Key: KeyCmd, Title: "Key command", About: "Command that prints this account's API key.",
				Help:    "Runs again before the previous key expires. Overrides the saved key and environment variable.",
				Default: "", Empty: true, Custom: true, Advanced: true, Domain: providerDomain("List", "Connect", "RemoveAccount")})
	}
	return settings
}

// Arranged returns settings ordered with everyday settings first and advanced settings last.
func Arranged(settings []config.Setting) []config.Setting {
	arranged := slices.Clone(settings)
	slices.SortStableFunc(arranged, func(a, b config.Setting) int {
		switch {
		case a.Advanced == b.Advanced:
			return 0
		case b.Advanced:
			return -1
		}
		return 1
	})
	return arranged
}

// Under prefixes each setting key with prefix.
func Under(prefix string, settings []config.Setting) []config.Setting {
	out := make([]config.Setting, len(settings))
	for i, setting := range settings {
		setting.Key = prefix + "." + setting.Key
		out[i] = setting
	}
	return out
}

// Instance returns the configuration settings schema for a provider instance.
func Instance(kind, title, base, baseEnv, keyHeader string, own bool, accounts func() []config.Option) []config.Setting {
	var env []string
	if baseEnv != "" {
		env = []string{baseEnv}
	}
	if keyHeader == "" {
		keyHeader = BearerHeader
	}
	return []config.Setting{
		{Key: Type, Title: "Kind", About: "Provider type.", Default: kind, Internal: true, Custom: true, Domain: providerDomain("List", "Add")},
		{Key: Title, Title: "Name", About: "Provider display name.", Default: title, Custom: true, Domain: providerDomain("List", "Rename")},
		{Key: Enabled, Title: "Enabled", About: "Use this provider for requests and model lists.",
			Help: "Turn it off to keep the provider and its accounts without using them.", Default: true, Custom: true,
			Domain: providerDomain("List", "SetEnabled")},
		{Key: DefaultModel, Title: "Default model", About: "Model new sessions on this provider use.",
			Help: "Leave empty to use a model from the provider's list.", Default: "", Empty: true, Picks: PickModel, Custom: true,
			Domain: providerDomain("List", "Models", "MoveRetired", "SetDefaultModel")},
		{Key: Models, Title: "Models", About: "Models available in the picker.",
			Help: "Leave empty to include all listed models.", Default: []string{}, Empty: true, Picks: PickModel, Custom: true,
			Domain: providerDomain("List", "Models", "SetOffered", "MoveRetired", "SetModels")},
		{Key: Account, Title: "Account", About: "Account used for requests.", Default: Sequential, Names: accounts, Picks: PickAccount,
			Custom: true, Domain: providerDomain("List", "UseAccount"), Options: func() []config.Option {
				return append([]config.Option{
					{Value: Sequential, Title: "Sequential", About: "Use each account in order until the account limit is reached"},
					{Value: Rotation, Title: "Rotation", About: "Spread sessions across the accounts in rotation"},
					{Value: RoundRobin, Title: "Round robin", About: "Move to the next account on each selection"},
					{Value: Random, Title: "Random", About: "Pick a random account on each selection"}}, accounts()...)
			}},
		{Key: BaseURL, Title: "Address", About: "Provider API address.",
			Help: "Also called the Base URL in provider documentation.", Default: base, Env: env, Custom: own, Advanced: !own,
			Domain: providerDomain("List", "SetAddress")},
		{Key: APIMode, Title: "Request format", About: "API format for this provider.",
			Help: "Leave empty to choose based on the provider and model.", Default: "", Empty: true, Options: Modes, Advanced: true},
		{Key: KeyHeader, Title: "Key header", About: "Header that carries this provider's API key.",
			Help:    "Change this if the provider documentation specifies another header. Sign-in tokens always use a bearer token.",
			Default: keyHeader, Options: KeyHeaders, Advanced: true},
		{Key: RequestTimeout, Title: "Timeout", About: "Maximum request duration.", Default: time.Duration(0),
			Empty: true, Follows: transportconfig.APITimeout, Min: config.Bound(time.Second), Advanced: true},
		{Key: StaleTimeout, Title: "Idle timeout", About: "Maximum pause in a reply before retrying.",
			Help: "Leave empty to use the request-based timeout in Connections.", Default: time.Duration(0), Empty: true,
			Min: config.Bound(time.Second), Advanced: true},
		{Key: ModelTimeouts, Title: "Model timeouts", About: "Timeout overrides for individual models.", Default: map[string]any{}, Advanced: true,
			Custom: true, Domain: providerDomain("List", "Models", "SetModelTimeouts", "RemoveModelTimeouts"),
			// Seconds may have a fraction, as the timeouts ProviderService sets and lists do, so the defaults are floats.
			Entry: &config.Entry{Noun: "model", Name: "Model", Fields: []config.Setting{
				{Key: ModelRequestTimeout, Title: "Timeout", About: "Maximum request duration for this model.", Help: "Leave empty to use the provider's value.",
					Default: 0.0, Empty: true,
					Least: config.Num(1), Counts: "seconds"},
				{Key: ModelStaleTimeout, Title: "Idle timeout", About: "Maximum pause in this model's reply.", Help: "Leave empty to use the provider's value.",
					Default: 0.0, Empty: true,
					Least: config.Num(1), Counts: "seconds"},
			}}},
		{Key: CACert, Title: "CA certificate", About: "PEM file of trusted certificate authorities.",
			Help: "Used alongside this computer's trusted authorities.", Default: "", Advanced: true, Path: &config.Path{Kind: config.PathFile, Exists: true}},
		{Key: VerifyTLS, Title: "Verify certificate", About: "Verify the server's TLS certificate.",
			Help: "Disable only for your own server with an untrusted certificate.", Default: true, Advanced: true},
		{Key: ExtraHeaders, Title: "Headers", About: "Headers sent with every request to this provider.",
			Help: "Overrides default headers except those managed by icebath. Use ${NAME} to reference a vault secret.", Default: map[string]any{}, Advanced: true,
			Entry: &config.Entry{Noun: "header", Name: "Header name", IgnoreCase: true, Fields: []config.Setting{
				{Title: "Value", About: "Header value.", Default: ""}}}},
		{Key: ExtraQuery, Title: "Query parameters", About: "Query parameters to add to every provider request.",
			Help: "Use for parameters required by a proxy. Use ${NAME} to reference a vault secret.", Default: map[string]any{}, Advanced: true,
			Entry: &config.Entry{Noun: "parameter", Name: "Parameter name", Fields: []config.Setting{
				{Title: "Value", About: "Parameter value.", Default: ""}}}},
		{Key: AffinityHeader, Title: "Session affinity", About: "Header carrying the session ID for routing requests to the same server.",
			Default: "", Empty: true, Advanced: true},
		{Key: ExtraBody, Title: "Request fields", About: "Fields added to the body of every request to this provider.",
			Help: "Request fields with the same name take precedence. Use ${NAME} to reference a vault secret.", Default: map[string]any{}, Advanced: true,
			Entry: &config.Entry{Noun: "field", Name: "Field name"}},
		{Key: ModelBodies, Title: "Model request fields", About: "Fields added to the body of requests for a single model.",
			Help: "Overrides the provider's request fields for that model.", Default: map[string]any{}, Advanced: true,
			Entry: &config.Entry{Noun: "model", Name: "Model"}},
		{Key: Discover, Title: "List models", About: "Ask the provider's server for the models it offers.",
			Help: "Turn it off to offer only the models picked in Models.", Default: true, Advanced: true},
		{Key: CatalogURL, Title: "Catalog address", About: "URL of a model catalog that orders and describes these models.",
			Help: "Takes precedence over the catalog address under Model list for this provider.", Default: "", Empty: true,
			Starts: []string{"http://", "https://"}, Advanced: true},
		{Key: PromptCacheMaxTTL, Title: "Prompt cache limit", About: "Maximum duration this provider caches a prompt.",
			Help: "A shorter duration in Connections still applies. Leave empty for no limit.", Default: "", Empty: true, Advanced: true,
			Options: config.Options(config.Option{Value: transportconfig.CacheShort, Title: "5 minutes"},
				config.Option{Value: transportconfig.CacheLong, Title: "1 hour"})},
		{Key: PromptParts, Title: "System prompt", About: "Parts of icebath's system prompt sent to this provider.",
			Help: "Leave empty to send what the service accepts: every part, or every part but those it refuses requests over. Custom " +
				"instructions, a personality and a subagent's task are always sent.", Default: []string{}, Empty: true, Options: promptconfig.Options,
			Apply: config.NextMessage, Advanced: true},
	}
}

func PromptChoice(cfg *config.Config, provider string) ([]string, bool) {
	if cfg == nil || provider == "" {
		return nil, false
	}
	chosen := cast.ToStringSlice(cfg.View(Key).View(provider).Get(PromptParts))
	if len(chosen) == 0 {
		return nil, false
	}
	if slices.Contains(chosen, promptconfig.None) {
		return nil, true
	}
	return slices.DeleteFunc(promptconfig.Parts(), func(part string) bool { return !slices.Contains(chosen, part) }), true
}

// Modes returns supported API format options.
func Modes() []config.Option {
	return []config.Option{
		{Value: "chat_completions", Title: "OpenAI chat completions"},
		{Value: "codex_responses", Title: "OpenAI responses"},
		{Value: "anthropic_messages", Title: "Anthropic messages"},
		{Value: "gemini_native", Title: "Gemini generateContent"},
		{Value: "bedrock_converse", Title: "Bedrock Converse"},
		{Value: "codex_app_server", Title: "Codex app", About: "Run the agent through Codex using the OpenAI Responses API"},
	}
}

// KeyHeaders returns supported API key header options.
func KeyHeaders() []config.Option {
	return []config.Option{
		{Value: BearerHeader, Title: "Bearer token", About: "Sends Authorization: Bearer with the key"},
		{Value: XAPIKeyHeader, Title: "x-api-key", About: "Sends the key in x-api-key with the anthropic-version header"},
		{Value: APIKeyHeader, Title: "api-key", About: "Sends the key in the api-key header"},
		{Value: GoogAPIKeyHeader, Title: "x-goog-api-key", About: "Sends the key in the x-goog-api-key header"},
	}
}

// AccountTitle returns the display-name setting for an account.
func AccountTitle(name string) config.Setting {
	return config.Setting{Key: Title, Title: "Name", About: "Account display name.", Default: name, Custom: true,
		Domain: providerDomain("List", "Connect", "RenameAccount")}
}

// APIKey returns the default API key setting for an account.
func APIKey() config.Setting {
	return config.Setting{Key: APIKeyField, Title: "API key", About: "Your API key for this account.", Default: "", Secret: true, Custom: true,
		Domain: providerDomain("List", "Connect", "KeepKey", "RemoveAccount")}
}
