package config

import (
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
)

// Providers of a profile, each under its name
const Key = "providers"

// The item of a provider's Models that offers none of its models in the model list, the models after it kept for when it is listed
// again. It starts with @, which no model id does
const NoModels = "@none"

// Names of the settings of one provider, below its name
const (
	// Kind of the provider, by the name of its spec
	Type         = "type"
	Title        = "title"
	BaseURL      = "base_url"
	DefaultModel = "default_model"
	// The models of the provider the model list offers: every one when empty, those listed, or none while the list holds NoModels
	Models = "models"
	// Account in use
	Account = "account"
	// Accounts, each under its name, keeping its title and the fields of the kind
	Accounts = "accounts"
	// API key of an account
	APIKeyField = "api_key"
	// Provider of the models.dev registry whose details its models take, for an endpoint of one's own
	CatalogProvider = "catalog_provider"
	// What a provider held to one account does once that account reaches its limit
	OnExhausted = "on_exhausted"
	// Places its credential may not come from: environment variables and other programs, by name
	Ignored = "ignored"
	// Seconds one request may take, and a stream may stay silent, before it is given up; 0 leaves them to the transports' settings
	RequestTimeout = "request_timeout_seconds"
	StaleTimeout   = "stale_timeout_seconds"
	// Both by model id, each a table of timeout_seconds and stale_timeout_seconds over the provider's own
	ModelTimeouts = "model_timeouts"
	// Names of the two in a model's table
	ModelRequestTimeout = "timeout_seconds"
	ModelStaleTimeout   = "stale_timeout_seconds"
	// Certificate authorities its server's certificate is checked against besides the system's, and whether it is checked at all
	CACert    = "ssl_ca_cert"
	VerifyTLS = "ssl_verify"
	// Headers every request to it carries, over the built in ones, and the query parameters every request address carries
	ExtraHeaders = "extra_headers"
	ExtraQuery   = "extra_query"
	// Header its requests carry the session id in, for a server that keeps a session on one backend. Empty for none
	AffinityHeader = "session_affinity_header"
	// API its requests take, the kind's own when empty
	APIMode = "api_mode"
	// Program a provider of a kind that runs one starts, and the arguments it starts it with, over what the kind says
	Command = "command"
	Args    = "args"
	// Whether the provider serves requests and model lists, on by default
	Enabled = "enabled"
	// Fields every request body to the provider carries, and those of one model by its id, which go over them
	ExtraBody   = "extra_body"
	ModelBodies = "model_extra_body"
	// Whether the model list asks the provider's server for its models, on by default; off offers the models picked in Models alone
	Discover = "discover_models"
	// Longest the provider may keep a prompt cached, empty for no limit beyond the duration the transports pick
	PromptCacheMaxTTL = "prompt_cache_max_ttl"
	// Header the provider's API keys go in, one of the values below: a bearer token unless the kind or the user names another
	KeyHeader = "key_header"
)

// Values of KeyHeader. BearerHeader sends Authorization: Bearer and the key, XAPIKeyHeader sends x-api-key with the anthropic-version
// header that form needs, APIKeyHeader sends api-key and GoogAPIKeyHeader sends x-goog-api-key
const (
	BearerHeader     = "bearer"
	XAPIKeyHeader    = "x-api-key"
	APIKeyHeader     = "api-key"
	GoogAPIKeyHeader = "x-goog-api-key"
)

// Values of Account that name no one account. Sequential, the default, tries the accounts in order and goes on to the next when one
// reaches its limit. Rotation has the accounts marked to take turns take turns, each new session taking the one with the fewest sessions
// on it. RoundRobin takes every account in order, the one picked going to the back each time. Random picks any account each time
const (
	Sequential = "@sequential"
	Rotation   = "@rotate"
	RoundRobin = "@round_robin"
	Random     = "@random"
)

// What a provider held to one account does at its limit
const (
	Fail   = "fail"
	Rotate = "rotate"
)

// Names of the fields every account keeps, below its name
const (
	// Takes part in the provider's rotation
	InRotation = "rotate"
	// Place in the order the provider's accounts are tried, lowest first
	Priority = "priority"
	// Environment variable the account reads its key from, for a key kept outside icebath
	KeyEnv = "key_env"
	// Command that prints the account's key for each request, in place of the saved key and the variable
	KeyCmd = "key_cmd"
	// The principal the sign-in stated, such as an email, kept by Connect through every renewal. Never a secret
	Identity = "identity"
	// Program whose sign-in on this computer the account uses, for a sign-in another program keeps and renews
	Program = "program"
	// Sign-in of an extension the account was signed in with, as extension/name, what the extension keeps of it to renew it, and when its
	// key stops working in Unix milliseconds, 0 for never
	SignIn        = "sign_in"
	SignInKept    = "sign_in_kept"
	SignInExpires = "sign_in_expires"
)

// Settings of a provider for what it does when an account runs out and the places its credential may not come from, each changed on the
// provider's page
func Rotations() []config.Setting {
	return []config.Setting{
		{Key: OnExhausted, Title: "Account limit", About: "What to do when the active account reaches its limit.", Default: Fail,
			Custom: true, Options: config.Options(config.Option{Value: Fail, Title: "Stop"},
				config.Option{Value: Rotate, Title: "Switch", About: "Switch accounts"})},
		{Key: Ignored, Title: "Excluded sources", About: "Exclude these environment variables and programs from credential detection.", Default: []string{},
			Split: config.SplitLines, Internal: true, Custom: true},
	}
}

// Kept returns the fields every account has besides its type's fields: rotation, order, the sign-in program when the account uses a
// program, and who its sign-in signed in as. An account of a kind that keeps an API key also has the variable and the command its key
// can come from. Each is changed on the account's page.
func Kept(keyed bool) []config.Setting {
	settings := []config.Setting{
		{Key: InRotation, Title: "Rotation", About: "Include this account in automatic account selection.", Default: false, Custom: true},
		{Key: Program, Title: "Program", About: "Local program that supplies this account's sign-in.", Default: "", Empty: true,
			Internal: true, Custom: true},
		{Key: Priority, Title: "Order", About: "Account priority. Lower values are tried first.", Default: 0, Internal: true,
			Custom: true},
		{Key: SignIn, Title: "Signed in with", About: "Extension used to sign in.", Default: "", Empty: true,
			Internal: true, Custom: true},
		{Key: SignInKept, Title: "Sign-in state", About: "Data the extension uses to renew this account.", Default: "",
			Secret: true, Internal: true, Custom: true},
		{Key: SignInExpires, Title: "Key expiry", About: "When the extension's key expires.",
			Help: "Unix timestamp in milliseconds.", Default: 0, Empty: true, Least: config.Num(1), Counts: config.Plain, Internal: true, Custom: true},
		{Key: Identity, Title: "Signed in as", About: "Who the sign-in belongs to, as the service named them.", Default: "", Empty: true,
			Internal: true, Custom: true},
	}
	if keyed {
		settings = append(settings,
			config.Setting{Key: KeyEnv, Title: "Variable", About: "Environment variable containing the API key.",
				Help: "Overrides the saved key.", Default: "", Custom: true},
			config.Setting{Key: KeyCmd, Title: "Key command", About: "Command that prints this account's API key.",
				Help:    "Runs again when the last key it printed is about to expire. Takes the place of the saved key and the variable.",
				Default: "", Empty: true, Custom: true, Advanced: true})
	}
	return settings
}

// Settings in the order a section lists them: everyday ones first, then those behind Advanced, each in the order given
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

// Settings with their keys put below the prefix
func Under(prefix string, settings []config.Setting) []config.Setting {
	out := make([]config.Setting, len(settings))
	for i, setting := range settings {
		setting.Key = prefix + "." + setting.Key
		out[i] = setting
	}
	return out
}

// Settings every provider keeps, with the defaults of its kind. Own says its address is the user's to give, as a server of their own's
// is, which its page then shows among its options. keyHeader is the header the kind's API keys go in, a bearer token when empty.
// accounts gives the provider's accounts by name with their titles. The default model starts empty, and the models host takes a model
// from the provider's list until the user sets it
func Instance(kind, title, base, baseEnv, keyHeader string, own bool, accounts func() []config.Option) []config.Setting {
	var env []string
	if baseEnv != "" {
		env = []string{baseEnv}
	}
	if keyHeader == "" {
		keyHeader = BearerHeader
	}
	return []config.Setting{
		{Key: Type, Title: "Kind", About: "Provider type.", Default: kind, Internal: true, Custom: true},
		{Key: Title, Title: "Name", About: "Provider display name.", Default: title, Custom: true},
		{Key: Enabled, Title: "Enabled", About: "Use this provider for requests and model lists.",
			Help: "Turn it off to keep the provider and its accounts without using them.", Default: true, Custom: true},
		{Key: DefaultModel, Title: "Default model", About: "Model new sessions on this provider use.",
			Help: "Leave empty to use a model from the provider's list.", Default: "", Empty: true, Picks: PickModel, Custom: true},
		{Key: Models, Title: "Models", About: "Models available in the picker.",
			Help: "Leave empty to include all listed models.", Default: []string{}, Empty: true, Picks: PickModel, Custom: true},
		{Key: Account, Title: "Account", About: "Account used for requests.", Default: Sequential, Names: accounts, Picks: PickAccount,
			Custom: true, Options: func() []config.Option {
				return append([]config.Option{
					{Value: Sequential, Title: "Sequential", About: "Use each account in order until it reaches its limit"},
					{Value: Rotation, Title: "Rotation", About: "Spread sessions across the accounts in rotation"},
					{Value: RoundRobin, Title: "Round robin", About: "Move to the next account each time one is picked"},
					{Value: Random, Title: "Random", About: "Pick any account at random each time one is needed"}}, accounts()...)
			}},
		{Key: BaseURL, Title: "Address", About: "Provider API endpoint.",
			Help: "Also called the Base URL in provider documentation.", Default: base, Env: env, Custom: own, Advanced: !own},
		{Key: APIMode, Title: "Request format", About: "API format for this provider.",
			Help: "Leave empty to choose based on the provider and model.", Default: "", Empty: true, Options: Modes, Advanced: true},
		{Key: KeyHeader, Title: "Key header", About: "Header that carries this provider's API key.",
			Help: "Change it when the provider's API docs name another header. Until it is set, a provider may send the key in " +
				"another header over one API. Sign-in tokens always go as a bearer token.",
			Default: keyHeader, Options: KeyHeaders, Advanced: true},
		{Key: RequestTimeout, Title: "Timeout", About: "Maximum request duration.", Default: time.Duration(0),
			Empty: true, Follows: transportconfig.APITimeout, Min: config.Bound(time.Second), Advanced: true},
		{Key: StaleTimeout, Title: "Idle timeout", About: "Maximum pause in a reply before retrying.",
			Help: "Leave empty to use the request-based timeout in Connections.", Default: time.Duration(0), Empty: true,
			Min: config.Bound(time.Second), Advanced: true},
		{Key: ModelTimeouts, Title: "Model timeouts", About: "Timeout overrides for individual models.", Default: map[string]any{}, Advanced: true,
			Custom: true, Entry: &config.Entry{Noun: "model", Name: "Model", Fields: []config.Setting{
				{Key: ModelRequestTimeout, Title: "Timeout", About: "Maximum request duration for this model.", Help: "Leave empty to use the provider's value.",
					Default: 0, Empty: true,
					Least: config.Num(1), Counts: "seconds"},
				{Key: ModelStaleTimeout, Title: "Idle timeout", About: "Maximum pause in this model's reply.", Help: "Leave empty to use the provider's value.",
					Default: 0, Empty: true,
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
			Help: "Use for parameters required by a gateway. Use ${NAME} to reference a vault secret.", Default: map[string]any{}, Advanced: true,
			Entry: &config.Entry{Noun: "parameter", Name: "Parameter name", Fields: []config.Setting{
				{Title: "Value", About: "Parameter value.", Default: ""}}}},
		{Key: AffinityHeader, Title: "Session affinity", About: "Header carrying the session ID for routing requests to the same backend.",
			Default: "", Empty: true, Advanced: true},
		{Key: ExtraBody, Title: "Request fields", About: "Fields added to the body of every request to this provider.",
			Help: "Request fields of the same name win. Use ${NAME} to reference a vault secret.", Default: map[string]any{}, Advanced: true,
			Entry: &config.Entry{Noun: "field", Name: "Field name"}},
		{Key: ModelBodies, Title: "Model request fields", About: "Fields added to the body of requests for one model.",
			Help: "They go over the provider's request fields for that model.", Default: map[string]any{}, Advanced: true,
			Entry: &config.Entry{Noun: "model", Name: "Model"}},
		{Key: Discover, Title: "List models", About: "Ask the provider's server for the models it offers.",
			Help: "Turn it off to offer only the models picked in Models.", Default: true, Advanced: true},
		{Key: PromptCacheMaxTTL, Title: "Prompt cache limit", About: "Longest time this provider may keep a prompt cached.",
			Help: "A shorter duration in Connections still applies. Leave empty for no limit.", Default: "", Empty: true, Advanced: true,
			Options: config.Options(config.Option{Value: transportconfig.CacheShort, Title: "5 minutes"},
				config.Option{Value: transportconfig.CacheLong, Title: "1 hour"})},
	}
}

// APIs a provider's requests can take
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

// Headers a provider's API key can go in
func KeyHeaders() []config.Option {
	return []config.Option{
		{Value: BearerHeader, Title: "Bearer token", About: "Sends Authorization: Bearer with the key"},
		{Value: XAPIKeyHeader, Title: "x-api-key", About: "Sends the key in x-api-key with the anthropic-version header"},
		{Value: APIKeyHeader, Title: "api-key", About: "Sends the key in the api-key header"},
		{Value: GoogAPIKeyHeader, Title: "x-goog-api-key", About: "Sends the key in the x-goog-api-key header"},
	}
}

// Title every account keeps, changed by renaming the account on its page
func AccountTitle(name string) config.Setting {
	return config.Setting{Key: Title, Title: "Name", About: "Account display name.", Default: name, Custom: true}
}

// API key of an account, the field an account keeps when its kind names none, changed on the account's page
func APIKey() config.Setting {
	return config.Setting{Key: APIKeyField, Title: "API key", About: "Your API key for this account.", Default: "", Secret: true, Custom: true}
}
