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
// again; it starts with @, which no model id does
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
	// Header its requests carry the session id in, for a server that keeps a session on one backend; empty for none
	AffinityHeader = "session_affinity_header"
	// API its requests take, the kind's own when empty
	APIMode = "api_mode"
	// Program a provider of a kind that runs one starts, and the arguments it starts it with, over what the kind says
	Command = "command"
	Args    = "args"
)

// Value of Account that has the accounts marked to take turns take turns, each new session taking the one with the fewest sessions on it
const Rotation = "@rotate"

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
	// Program whose sign-in on this computer the account uses, such as Claude Code, for a sign-in another program keeps and renews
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
		{Key: OnExhausted, Title: "When an account runs out", About: "What happens when the account in use reaches its limit.", Default: Fail,
			Custom: true, Options: config.Options(config.Option{Value: Fail, Title: "Stop"},
				config.Option{Value: Rotate, Title: "Move on", About: "Go on with the other accounts"})},
		{Key: Ignored, Title: "Left out", About: "Variables and programs the provider takes no key or sign-in from.", Default: []string{},
			Split: config.SplitLines, Internal: true, Custom: true},
	}
}

// Fields every account keeps besides those of its kind: its taking turns, its place, and the program whose sign-in it uses when it uses
// one, each changed on the account's page
func Kept(keyed bool) []config.Setting {
	settings := []config.Setting{
		{Key: InRotation, Title: "Takes turns", About: "Take turns with the other accounts of this provider that take turns.", Default: false, Custom: true},
		{Key: Program, Title: "Program", About: "The program on this computer whose sign-in this account uses.", Default: "", Empty: true,
			Internal: true, Custom: true},
		{Key: Priority, Title: "Order", About: "The place among the accounts of this provider, lowest tried first.", Default: 0, Internal: true,
			Custom: true},
		{Key: SignIn, Title: "Signed in with", About: "The extension this account was signed in with.", Default: "", Empty: true,
			Internal: true, Custom: true},
		{Key: SignInKept, Title: "Sign-in state", About: "What the extension keeps to renew this account.", Default: "",
			Secret: true, Internal: true, Custom: true},
		{Key: SignInExpires, Title: "Key expires", About: "When the key from the extension stops working.",
			Help: "A time in Unix milliseconds.", Default: 0, Empty: true, Least: config.Num(1), Counts: config.Plain, Internal: true, Custom: true},
	}
	if keyed {
		settings = append(settings, config.Setting{Key: KeyEnv, Title: "Variable", About: "The environment variable that holds the API key.",
			Help: "Read in place of an API key kept here.", Default: "", Custom: true})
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

// Settings every provider keeps, with the defaults of its kind; own says its address is the person's to give, as a server of their own's
// is, which its page then shows among its options. accounts gives the provider's accounts by name with their titles
func Instance(kind, title, base, baseEnv, model string, own bool, accounts func() []config.Option) []config.Setting {
	var env []string
	if baseEnv != "" {
		env = []string{baseEnv}
	}
	return []config.Setting{
		{Key: Type, Title: "Kind", About: "The kind of provider this is.", Default: kind, Internal: true, Custom: true},
		{Key: Title, Title: "Name", About: "The name this provider is shown by.", Default: title, Custom: true},
		{Key: DefaultModel, Title: "Default model", About: "The model used when no other is picked.", Default: model, Picks: PickModel, Custom: true},
		{Key: Models, Title: "Models", About: "The models of this provider that the model list offers.",
			Help: "Empty offers every model the provider lists.", Default: []string{}, Empty: true, Picks: PickModel, Custom: true},
		{Key: Account, Title: "Account used", About: "Which account requests are made with.", Default: "", Names: accounts, Picks: PickAccount,
			Custom: true, Options: func() []config.Option {
				return append([]config.Option{{Title: "In order", About: "The first that works, then the next when one runs out"},
					{Value: Rotation, Title: "Take turns", About: "The accounts that take turns, in the rotation order"}}, accounts()...)
			}},
		{Key: BaseURL, Title: "Address", About: "The address that requests to this provider are sent to.",
			Help: "The server's own documentation may call it the Base URL.", Default: base, Env: env, Custom: own, Advanced: !own},
		{Key: APIMode, Title: "Request format", About: "Which API the requests to this provider use.",
			Help: "Empty picks one by the provider and the model.", Default: "", Empty: true, Options: Modes, Advanced: true},
		{Key: RequestTimeout, Title: "Timeout", About: "How long one request may take before it is given up.", Default: time.Duration(0),
			Empty: true, Follows: transportconfig.APITimeout, Min: config.Bound(time.Second), Advanced: true},
		{Key: StaleTimeout, Title: "Silence", About: "How long a reply may stay silent before the request is sent again.",
			Help: "Empty works one out from the request, as Connections says.", Default: time.Duration(0), Empty: true,
			Min: config.Bound(time.Second), Advanced: true},
		{Key: ModelTimeouts, Title: "Limits by model", About: "Time limits for single models of this provider.", Default: map[string]any{}, Advanced: true,
			Custom: true, Entry: &config.Entry{Noun: "model", Name: "Model", Fields: []config.Setting{
				{Key: ModelRequestTimeout, Title: "Timeout", About: "How long one request to this model may take.", Help: "Empty takes the provider's.",
					Default: 0, Empty: true,
					Least: config.Num(1), Counts: "seconds"},
				{Key: ModelStaleTimeout, Title: "Silence", About: "How long a reply of this model may stay silent.", Help: "Empty takes the provider's.",
					Default: 0, Empty: true,
					Least: config.Num(1), Counts: "seconds"},
			}}},
		{Key: CACert, Title: "CA certificate", About: "A PEM file of authorities that the server's certificate is checked against.",
			Help: "Used besides the authorities this computer trusts.", Default: "", Advanced: true, Path: &config.Path{Kind: config.PathFile, Exists: true}},
		{Key: VerifyTLS, Title: "Check certificate", About: "Check the TLS certificate of the server.",
			Help: "Turn this off only for a server of your own whose certificate nothing vouches for.", Default: true, Advanced: true},
		{Key: ExtraHeaders, Title: "Headers", About: "Headers sent with every request to this provider.",
			Help: "A header set here goes over the built-in one of the same name, except those icebath sets itself. Write ${NAME} for a " +
				"secret kept in the vault.", Default: map[string]any{}, Advanced: true,
			Entry: &config.Entry{Noun: "header", Name: "Header name", IgnoreCase: true, Fields: []config.Setting{
				{Title: "Value", About: "The text the header carries.", Default: ""}}}},
		{Key: ExtraQuery, Title: "Query", About: "Query parameters added to the address of every request to this provider.",
			Help: "A gateway in front of the model may ask for them. Write ${NAME} for a secret kept in " +
				"the vault.", Default: map[string]any{}, Advanced: true,
			Entry: &config.Entry{Noun: "parameter", Name: "Parameter name", Fields: []config.Setting{
				{Title: "Value", About: "The text the parameter carries.", Default: ""}}}},
		{Key: AffinityHeader, Title: "Affinity", About: "The header that tells the session ID to a server that keeps each session in one place.",
			Default: "", Empty: true, Advanced: true},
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
		{Value: "codex_app_server", Title: "Codex app", About: "The Codex program does the work, over OpenAI responses"},
	}
}

// Title every account keeps, changed by renaming the account on its page
func AccountTitle(name string) config.Setting {
	return config.Setting{Key: Title, Title: "Name", About: "The name this account is shown by.", Default: name, Custom: true}
}

// API key of an account, the field an account keeps when its kind names none, changed on the account's page
func APIKey() config.Setting {
	return config.Setting{Key: APIKeyField, Title: "API key", About: "Your API key for this account.", Default: "", Secret: true, Custom: true}
}
