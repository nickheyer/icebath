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
		About:  "Extra tools for the agent",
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
			{Key: AutoReload, Title: "Follow settings", About: "Reconnect MCP servers when their settings change.",
				Help: "When off, changes wait for Reconnect or /reload-mcp, which keeps the model's prompt cache.", Default: true},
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

// OAuth, Sampling, Elicitation, Identity and Filter are the keys for the server field groups. Each group is a table inside the server
// entry and has a separate page inside the server Advanced page
const (
	OAuth       = "oauth"
	Sampling    = "sampling"
	Elicitation = "elicitation"
	Identity    = "identity_header"
	Filter      = "tools"
)

// Server entry field keys that other code reads and writes by name: the on switch, the sign-in and the agent tool lists, which the
// server page changes in separate views, and the address, command, arguments, variables and headers that set how the server connects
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

// Context lists the ${NAME} variables in server settings that come from the session that uses the server, never from a saved value: the
// home folder, the session folder and the base name for that folder, the path separator under two names, and the download folder for a
// catalog server
var Context = []string{"userHome", "workspaceFolder", "workspaceFolderBasename", "pathSeparator", "/", "INSTALL_DIR"}

// supply reports which ${NAME} values server settings can use beyond the profile variables: the session values in Context and the
// values saved under Values. A profile variable wins over a saved value with the same name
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

// way is the connection type for a server field: either type, a command on this computer, or an address
type way int

const (
	either way = iota
	local
	reached
)

// of reports whether a field with this way belongs to a server reached at an address when remote is true, or to a server that runs on
// this computer when remote is false
func (w way) of(remote bool) bool {
	return w == either || w == reached && remote || w == local && !remote
}

// field is one field in a server entry, with the connection way for the field. A field outside a group is keyed inside the entry. A
// field in a group is keyed inside that group, and group is the group key
type field struct {
	way     way
	group   string
	setting config.Setting
}

// group is a server field group with a separate page inside the server Advanced page: the table key, the title, the description, the
// connection way for the group and the group fields
type group struct {
	key, title, about string
	way               way
	fields            []config.Setting
}

// Part is a server field group with a separate page inside the server Advanced page: the table key, the title and the description.
// Fields returns the group fields, keyed under the given prefix
type Part struct {
	Key, Title, About string
	Fields            func(prefix string) []config.Setting
}

// declared returns every server entry field from declare, built only once. Each server section that icebath builds starts from these
// fields, and the builders copy the fields and never change them
var declared = sync.OnceValue(declare)

// declare returns every field in a server entry, in the order the server page shows them: the fields for the connection way, then the
// fields for every server, then the redirect and TLS fields for a server at an address, and then the field groups. It is the single
// declaration for server settings, which the servers table, each server page and each group page all read. Every credential field is
// secret: the variable values, the header values, the OAuth client secret and the client key passphrase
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
		config.Setting{Key: "lazy", Title: "On demand", About: "Start the server only when the agent first uses a tool from this server.",
			Help: "Needs a tool list from an earlier connection.", Default: false},
		config.Setting{Key: "events", Title: "Events", About: "Allow event subscriptions that trigger agent runs.",
			Help: "Requires approval and a public HTTPS webhook listener.", Default: false},
		config.Setting{Key: "runs_code", Title: "Runs code", About: "This server executes agent-written commands or code.",
			Help: "Only enabled when terminal access is allowed.", Default: false},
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
			About: "Drop custom headers on redirects to another host, port or scheme.", Default: false, Advanced: true},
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

// groups returns the server field groups in Advanced page order. The sign-in group applies only to a server reached at an address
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
			{Key: "max_tool_rounds", Title: "Rounds", About: "Tool call answers in a row before the model must answer in text.",
				Help:    "A text answer starts the count again, and 0 allows no tool calls. A server that asks for more tool calls in a row gets an error.",
				Default: 5, Counts: "rounds", Least: config.Num(0)},
			{Key: "expose_client_tools", Title: "Tools", About: "Let model requests from the server offer the model tools.",
				Help: "The server runs each tool the model calls and sends the results back, within the Rounds limit.", Default: false},
			{Key: "log_level", Title: "Logging", About: "Detail level for request logging.", Default: "info",
				Options: config.Options(
					config.Option{Value: "debug", Title: "Debug", About: "Every request and answer in full"},
					config.Option{Value: "info", Title: "Info", About: "One line for each request and answer"},
					config.Option{Value: "warning", Title: "Warnings", About: "Warnings and errors"},
					config.Option{Value: "error", Title: "Errors", About: "Errors only"},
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
		{OAuth, "Sign-in", "OAuth client and sign-in addresses", reached, []config.Setting{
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
					config.Option{Value: "native", Title: "Native", About: "A program on this computer"},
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

// ServerField returns the declared server field for a key in the ServerFields form, such as sampling.timeout. When an entry has no value
// for the field, a reader uses the field Default and the field bounds. For an unknown key, it returns a setting with only the key set
func ServerField(key string) config.Setting {
	for _, f := range declared() {
		if f.setting.Key == key && f.group == "" || f.group != "" && f.group+"."+f.setting.Key == key {
			return f.setting
		}
	}
	return config.Setting{Key: key}
}

// ServerFields returns every server entry field in the servers table declaration, for both connection ways. Each field is keyed inside
// the entry, and a group field is keyed under the group key, such as oauth.client_secret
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

// Fields returns the settings for one server. Each setting is a field in the server entry under Servers, keyed under the prefix, and the
// server page shows each setting as an option row with the control for the setting type. The list has the fields for the connection way
// that remote selects, then the fields for every server, then the redirect and TLS fields for a server at an address, and leaves out the
// field groups. The server page changes the on switch, the sign-in and the agent tools in separate views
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

// Parts returns the server field groups for the connection way that remote selects, so the sign-in group appears only for a server
// reached at an address. Each part reads its fields from the server field declaration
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

// Only returns the keys for the server entry fields and field groups that belong only to one connection way: to an address when remote is
// true, otherwise to a command on this computer. The server page removes these keys when a server switches away from that connection way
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
