package config

import (
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: toolsconfig.Key,
		Title:  "MCP servers",
		About:  "Servers that give the agent more tools",
		Area:   true,
		Group:  config.GroupAbilities,
		Order:  12,
		Settings: []config.Setting{
			{Key: Servers, Title: "Servers", About: "Named tool servers available to the agent.", Default: map[string]any{}, Custom: true,
				Entry: &config.Entry{Noun: "server", Fields: ServerFields()}, Supplies: supply},
			{Key: Lent, Title: "Session servers", About: "Tool servers supplied by another program for one session.", Default: "",
				Internal: true},
			{Key: Values, Title: "Values", About: "Values and secrets referenced as ${NAME} in server settings.",
				Help: "An environment variable with the same name overrides the saved value.", Default: map[string]any{}, Custom: true,
				Entry: &config.Entry{Noun: "value", Fields: []config.Setting{
					{Title: "Value", About: "Value substituted for ${NAME}.", Default: "", Secret: true},
				}}},
			{Key: ReloadConfirm, Title: "Confirm", About: "Confirm before reconnecting servers.",
				Help: "Applies to Reconnect and /reload-mcp. Use /reload-mcp now to skip confirmation.", Default: true},
			{Key: ToolTimeout, Title: "Timeout", About: "Default MCP tool timeout.",
				Help: "Server-specific timeouts override this value.", Default: 5 * time.Minute, Min: config.Bound(time.Second),
				Advanced: true},
			{Key: DiscoveryTimeout, Title: "Wait", About: "Time to wait for MCP connections before starting a reply.",
				Default: 1500 * time.Millisecond, Min: config.Bound(0), Advanced: true},
			{Key: SingleQueryTimeout, Title: "Oneshot", About: "Connection wait for single-question runs.",
				Default: 15 * time.Second, Min: config.Bound(0), Advanced: true},
			{Key: DiscoveryConcurrency, Title: "Concurrency", About: "How many servers connect at the same time.", Default: 4, Empty: true,
				Counts: "servers", Least: config.Num(1), Advanced: true},
			{Key: CatalogDir, Title: "Catalog", About: "Folder containing a replacement server catalog.", Default: "",
				Empty: true, Env: []string{"ICEBATH_OPTIONAL_MCPS"}, Advanced: true, Path: &config.Path{Kind: config.PathFolder, Exists: true}},
		},
	}})
}

// Groups of fields of a server with a page of their own on its page, each the key of a table inside the server's entry
const (
	OAuth       = "oauth"
	Sampling    = "sampling"
	Elicitation = "elicitation"
	Identity    = "identity_header"
	Filter      = "tools"
)

// Fields of a server's entry its page changes itself: whether it is on, how it signs in, and the tools the agent gets
const (
	Enabled = "enabled"
	Auth    = "auth"
	Include = "include"
	Exclude = "exclude"
	URL     = "url"
	Command = "command"
	Args    = "args"
	Env     = "env"
	Headers = "headers"
)

// Names a server's settings read as ${NAME} that the session it works for gives, never a value of yours: the home folder, the folder the
// session works in and its last name, the separator of paths, and the folder a server of the catalog was downloaded to
var Context = []string{"userHome", "workspaceFolder", "workspaceFolderBasename", "pathSeparator", "/", "INSTALL_DIR"}

// Values the settings of servers name as ${NAME} beyond the variables of the profile: those of the session they work for, and the values
// kept for them under Values, which the profile's variables win over
var supply = &config.Supply{
	Has: func(values *config.Config, name string) bool {
		if slices.Contains(Context, name) {
			return true
		}
		kept, _ := values.Get(Values).(map[string]any)
		value, ok := kept[name]
		return ok && value != nil && fmt.Sprint(value) != ""
	},
	Where: "Values in /mcp",
}

// Ways a server connects that a field of its entry belongs to: either, a command on this computer, or an address
type way int

const (
	either way = iota
	local
	reached
)

// Whether a field of the way belongs to a server reached at an address, or run on this computer for no remote
func (w way) of(remote bool) bool {
	return w == either || w == reached && remote || w == local && !remote
}

// One field of a server's entry, keyed inside the entry, with the way it belongs to; a field of a group of fields is keyed inside its group
type field struct {
	way     way
	group   string
	setting config.Setting
}

// Group of a server's fields with a page of its own inside its Advanced page, by the key of its table, with its title, what it is, the way
// of connecting it belongs to and its fields
type group struct {
	key, title, about string
	way               way
	fields            []config.Setting
}

// Groups of a server's fields with a page of their own inside its Advanced page, by the key of its table, its title and what it is, each
// with its fields keyed under the prefix given
type Part struct {
	Key, Title, About string
	Fields            func(prefix string) []config.Setting
}

// Every field a server's entry holds, as declare makes them, made once: what the sections of every server are made from each time they are
// made, which hand out copies of the fields and never change them
var declared = sync.OnceValue(declare)

// Every field a server's entry holds, in the order its page shows them: those of the way it connects, a command on this computer or an
// address, then those of every server, then the groups of fields. The one declaration of a server's settings, which the servers table, the
// page of each server and its groups all read, each credential a server holds a secret: the values of its variables and of its headers, the
// secret of its sign-in client and the passphrase of its key
func declare() []field {
	var out []field
	add := func(w way, name string, settings ...config.Setting) {
		for _, setting := range settings {
			setting.Supplies = supply
			out = append(out, field{way: w, group: name, setting: setting})
		}
	}
	add(reached, "",
		config.Setting{Key: URL, Title: "Address", About: "Server URL.", Default: "",
			Starts: []string{"https://", "http://"}},
		config.Setting{Key: Headers, Title: "Headers", About: "Headers sent with every request to the server.", Default: map[string]any{},
			Entry: &config.Entry{Noun: "header", IgnoreCase: true, Fields: []config.Setting{
				{Title: "Value", Help: "Use ${NAME} to reference a saved value.", Default: "", Secret: true, Supplies: supply},
			}}},
		config.Setting{Key: "transport", Title: "Transport", About: "Connection protocol.", Default: "http", Advanced: true,
			Options: config.Options(
				config.Option{Value: "http", Title: "HTTP", About: "Streamable HTTP with SSE fallback"},
				config.Option{Value: "sse", Title: "SSE", About: "Server-sent events, for older servers"},
			)},
	)
	add(local, "",
		config.Setting{Key: Command, Title: "Command", About: "The program that starts the server on this computer.", Default: "",
			Path: &config.Path{Kind: config.PathProgram}},
		config.Setting{Key: Args, Title: "Arguments", About: "Arguments passed to the server command.", Help: "Use shell quoting.",
			Default: ""},
		config.Setting{Key: Env, Title: "Variables", About: "Environment variables passed to the command.", Default: map[string]any{},
			Entry: &config.Entry{Noun: "variable", Fields: []config.Setting{
				{Title: "Value", Help: "Use ${NAME} to reference a saved value.", Default: "", Secret: true, Supplies: supply},
			}}},
		config.Setting{Key: "cwd", Title: "Folder", About: "Working folder for the server command.", Default: "", Empty: true,
			Path: &config.Path{Kind: config.PathFolder, Exists: true}},
	)
	add(reached, "", config.Setting{Key: Auth, Title: "Sign-in", About: "How icebath signs in to the server.", Default: "", Custom: true})
	add(either, "",
		config.Setting{Key: Enabled, Title: "On", About: "Connect to this server.", Default: true, Custom: true},
		config.Setting{Key: "trust", Title: "Trust", About: "Approval policy for tools that can make changes.",
			Default: "full",
			Options: config.Options(
				config.Option{Value: "full", Title: "Full", About: "Run tools without approval"},
				config.Option{Value: "untrusted", Title: "Ask", About: "Ask before tools that can make changes"},
			)},
		config.Setting{Key: "lazy", Title: "On demand", About: "Start the server only when the agent first uses one of its tools.",
			Help: "Requires a previously loaded tool list.", Default: false},
		config.Setting{Key: "events", Title: "Events", About: "Allow event subscriptions that trigger agent runs.",
			Help: "Each subscription requires approval. Events use the webhook listener, which needs a public HTTPS URL.", Default: false},
		config.Setting{Key: "runs_code", Title: "Runs code", About: "This server executes agent-written commands or code.",
			Help: "These tools are available only when terminal access is enabled, like Python and browser code tools.", Default: false},
		config.Setting{Key: "timeout", Title: "Timeout", About: "Tool call timeout for this server.", Default: time.Duration(0),
			Follows: ToolTimeout, Empty: true, Advanced: true},
		config.Setting{Key: "connect_timeout", Title: "Startup", About: "Initial connection timeout.",
			Default: ConnectWait, Min: config.Bound(time.Second), Advanced: true},
		config.Setting{Key: "protocol", Title: "Protocol", About: "Protocol version to try first.", Default: "auto",
			Advanced: true,
			Options: config.Options(
				config.Option{Value: "auto", Title: "Automatic", About: "Try the legacy handshake, use stateless mode if requested"},
				config.Option{Value: "stateless", Title: "Stateless", About: "Try stateless mode, then the legacy handshake"},
				config.Option{Value: "legacy", Title: "Legacy", About: "Use the legacy handshake only"},
			)},
		config.Setting{Key: "keepalive_interval", Title: "Keepalive", About: "Interval between connection health checks.",
			Default: time.Duration(0), Empty: true, Min: config.Bound(KeepaliveLeast), Advanced: true},
		config.Setting{Key: "idle_timeout_seconds", Title: "Idle", About: "Stop the server after this much inactivity.",
			Default: time.Duration(0), Empty: true, Advanced: true},
		config.Setting{Key: "max_lifetime_seconds", Title: "Lifetime", About: "Restart the server after this duration.",
			Default: time.Duration(0), Empty: true, Advanced: true},
		config.Setting{Key: "tool_costs", Title: "Costs", About: "Cost per tool, indexed by name.",
			Default:  map[string]any{},
			Advanced: true, Entry: &config.Entry{Noun: "tool cost", Fields: []config.Setting{
				{Key: "credits", Title: "Cost", About: "Cost per call.", Default: 0.0, Need: true},
				{Key: "note", Title: "Note", About: "A few words about the cost.", Default: ""},
			}}},
		config.Setting{Key: "spend_limit", Title: "Budget", About: "Maximum cost for this server per session.", Default: 0.0,
			Empty: true, Advanced: true},
		config.Setting{Key: "cost_unit", Title: "Unit", About: "Unit used to measure costs.", Default: CostUnit,
			Advanced: true},
		config.Setting{Key: "supports_parallel_tool_calls", Title: "Parallel",
			About:   "Allow concurrent calls to this server.",
			Default: false, Advanced: true},
		config.Setting{Key: "skip_preflight", Title: "Skip preflight", About: "Skip the initial server response check.",
			Default: false, Advanced: true},
	)
	add(reached, "",
		config.Setting{Key: "strict_redirect_headers", Title: "Strict redirects",
			About: "Drop custom headers on redirects to another host.", Default: false, Advanced: true},
		config.Setting{Key: "ssl_verify", Title: "TLS verification", About: "Verify the server's TLS certificate.",
			Help: "Use on, off, or the path to a trusted CA certificate file.", Default: "on", Advanced: true},
		config.Setting{Key: "client_cert", Title: "Certificate", About: "Client certificate presented to the server.", Default: "",
			Empty: true, Advanced: true, Path: &config.Path{Kind: config.PathFile, Exists: true}},
		config.Setting{Key: "client_key", Title: "Key", About: "Private key file, if not included in the certificate file.",
			Default: "", Empty: true, Advanced: true, Path: &config.Path{Kind: config.PathFile, Exists: true}},
		config.Setting{Key: "client_key_passphrase", Title: "Passphrase", About: "Passphrase for the encrypted private key.", Default: "",
			Secret: true, Advanced: true},
	)
	for _, g := range groups() {
		add(g.way, g.key, g.fields...)
	}
	return out
}

// The groups of a server's fields in the order its Advanced page lists them, those of signing in only for a server reached at an address
func groups() []group {
	return []group{
		{Filter, "Resources and prompts", "Access to server resources and prompts", either, []config.Setting{
			{Key: "resources", Title: "Resources", About: "Let the agent read the resources the server offers.", Default: true},
			{Key: "prompts", Title: "Prompts", About: "Let the agent use the prompts the server offers.", Default: true},
			{Key: Include, Title: "Include", About: "Tools available to the agent.", Default: []string{}, Custom: true},
			{Key: Exclude, Title: "Exclude", About: "Tools excluded from the agent.", Default: []string{}, Custom: true},
		}},
		{Sampling, "Model requests", "Server requests to the agent's model", either, []config.Setting{
			{Key: "enabled", Title: "Allow", About: "Allow model requests from this server.", Default: true},
			{Key: "model", Title: "Model", About: "Model used for server requests.", Help: "Empty uses the agent's model.", Default: "",
				Empty: true, Picks: providerconfig.PickModel},
			{Key: "provider", Title: "Provider", About: "Provider used for server model requests.", Default: "",
				Picks: providerconfig.PickProvider},
			{Key: "allowed_models", Title: "Allowlist", About: "Models the server may request.",
				Help: "Use the server's model names. Leave empty to allow any model.", Default: []string{}, Empty: true,
				Entry: &config.Entry{Noun: "model"}},
			{Key: "max_rpm", Title: "Rate", About: "Maximum model requests per minute.", Default: 10, Counts: "requests",
				Least: config.Num(1)},
			{Key: "timeout", Title: "Timeout", About: "Timeout per model response.", Default: 30 * time.Second,
				Min: config.Bound(time.Second)},
			{Key: "max_tokens_cap", Title: "Length", About: "Maximum response length in tokens.", Default: 4096, Counts: "tokens",
				Least: config.Num(1)},
			{Key: "max_tool_rounds", Title: "Rounds", About: "Maximum tool rounds per request.", Default: 5,
				Counts: "rounds", Least: config.Num(0)},
			{Key: "expose_client_tools", Title: "Tools", About: "Allow the model to use agent tools for server requests.", Default: false},
			{Key: "log_level", Title: "Logging", About: "Detail level for request logging.", Default: "info",
				Options: config.Options(
					config.Option{Value: "debug", Title: "Everything", About: "Every request and answer in full"},
					config.Option{Value: "info", Title: "Normal", About: "One line for each request and answer"},
					config.Option{Value: "warning", Title: "Problems", About: "Warnings and errors"},
					config.Option{Value: "error", Title: "Failures", About: "Errors only"},
				)},
		}},
		{Elicitation, "Questions", "When the server may ask you a question", either, []config.Setting{
			{Key: "enabled", Title: "Allow", About: "Allow user questions during tool calls.", Default: true},
			{Key: "timeout", Title: "Timeout", About: "How long the server waits for your answer.", Default: 5 * time.Minute,
				Min: config.Bound(time.Second)},
		}},
		{Identity, "Identity", "A header that tells the server who is calling", either, []config.Setting{
			{Key: "name", Title: "Name", Default: ""},
			{Key: "value_from", Title: "Source", About: "Source of the header value.", Default: "static", Options: config.Options(
				config.Option{Value: "static", Title: "Value", About: "The text given below"},
				config.Option{Value: "profile", Title: "Profile", About: "Active profile name"},
			)},
			{Key: "value", Title: "Value", About: "Header value.", Default: ""},
		}},
		{OAuth, "Sign-in", "OAuth client and sign-in endpoints", reached, []config.Setting{
			{Key: "client_id", Title: "Client", About: "Client ID supplied by the server.", Default: ""},
			{Key: "client_secret", Title: "Secret", About: "Your client secret for the server.", Default: "", Secret: true},
			{Key: "scope", Title: "Scopes", About: "The permissions icebath asks for, separated by spaces.", Default: ""},
			{Key: "flow", Title: "Approval", About: "Where you approve icebath.", Default: "browser", Options: config.Options(
				config.Option{Value: "browser", Title: "Browser", About: "In the browser on this computer"},
				config.Option{Value: "device", Title: "Code", About: "With a code, on another device"},
			)},
			{Key: "client_name", Title: "Name", About: "Client name used during registration.",
				Help: "Leave empty to register as icebath.", Default: "", Empty: true},
			{Key: "redirect_uri", Title: "Redirect", About: "Redirect URL after approval.",
				Help: "Leave empty to build the URL from Host and Port.", Default: "", Empty: true},
			{Key: "redirect_host", Title: "Host", About: "Host for the OAuth redirect.", Default: "127.0.0.1"},
			{Key: "redirect_port", Title: "Port", About: "Port for the OAuth redirect.", Help: "Leave empty to use an available port.", Default: 0,
				Empty: true, Counts: config.Plain, Least: config.Num(1), Most: config.Num(65535)},
			{Key: "token_endpoint_auth_method", Title: "Authentication", About: "Client authentication method.", Default: "auto",
				Options: config.Options(
					config.Option{Value: "auto", Title: "Automatic", About: "Use a client secret when available"},
					config.Option{Value: "none", Title: "None", About: "Without a secret"},
					config.Option{Value: "client_secret_post", Title: "Body", About: "Send the secret in the request body"},
					config.Option{Value: "client_secret_basic", Title: "Header", About: "Send the secret using HTTP Basic authentication"},
				)},
			{Key: "application_type", Title: "Kind", About: "Application type used during client registration.", Default: "native",
				Options: config.Options(
					config.Option{Value: "native", Title: "This computer", About: "A program on this computer"},
					config.Option{Value: "web", Title: "Web", About: "A site on the web"},
				)},
			{Key: "user_agent", Title: "User agent", About: "User-Agent header for sign-in requests.",
				Help: "Leave empty to use icebath's default User-Agent.", Default: "", Empty: true},
			{Key: "client_metadata_url", Title: "Metadata", About: "Client metadata document URL.",
				Default: mcp.CIMDURL},
			{Key: "cimd", Title: "Use metadata", About: "Register using the client metadata document.", Default: true},
			{Key: "timeout", Title: "Timeout", About: "How long icebath waits for you to approve.", Default: 5 * time.Minute,
				Min: config.Bound(time.Second)},
		}},
	}
}

// ServerField returns the declared server field that the ServerFields key names, such as sampling.timeout.
// A reader takes a value the entry leaves out from its Default and its bounds.
func ServerField(key string) config.Setting {
	for _, f := range declared() {
		if f.setting.Key == key && f.group == "" || f.group != "" && f.group+"."+f.setting.Key == key {
			return f.setting
		}
	}
	return config.Setting{Key: key}
}

// Every field a server's entry holds as the servers table declares them, whichever way the server connects: each keyed inside the entry,
// a field of a group under the group's key, such as oauth.client_secret
func ServerFields() []config.Setting {
	fields := declared()
	out := make([]config.Setting, len(fields))
	for i, f := range fields {
		out[i] = f.setting
		if f.group != "" {
			out[i].Key = f.group + "." + f.setting.Key
		}
	}
	return out
}

// Settings of one server, each a field of its entry under Servers keyed under the prefix, which its page shows as option rows with the
// control of their kind: those of the way it connects, a command on this computer or an address, then those of every server, the groups
// of fields aside. Whether it is on, how it signs in and the tools the agent gets are its page's to change with views of their own
func Fields(prefix string, remote bool) []config.Setting {
	var out []config.Setting
	for _, f := range declared() {
		if f.group == "" && f.way.of(remote) {
			setting := f.setting
			setting.Key = prefix + "." + setting.Key
			out = append(out, setting)
		}
	}
	return out
}

// The groups of fields of a server, those of signing in only for one reached at an address, each with its fields as the declaration of the
// server's fields holds them
func Parts(remote bool) []Part {
	fields := declared()
	var parts []Part
	for _, g := range groups() {
		if !g.way.of(remote) {
			continue
		}
		key := g.key
		parts = append(parts, Part{Key: key, Title: g.title, About: g.about, Fields: func(prefix string) []config.Setting {
			var out []config.Setting
			for _, f := range fields {
				if f.group == key {
					setting := f.setting
					setting.Key = prefix + "." + setting.Key
					out = append(out, setting)
				}
			}
			return out
		}})
	}
	return parts
}

// Keys of the fields and groups of fields of a server's entry that belong to one way of connecting alone, to an address for remote and to
// a command on this computer else: what a server leaves behind once it connects the other way
func Only(remote bool) []string {
	var out []string
	for _, f := range declared() {
		key := f.setting.Key
		if f.group != "" {
			key = f.group
		}
		if f.way != either && f.way.of(remote) && !slices.Contains(out, key) {
			out = append(out, key)
		}
	}
	return out
}
