package config

import (
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1/mcpv1connect"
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
				Domain: &config.Domain{
					Domain:  "mcp",
					Service: mcpv1connect.McpServiceName,
					RPCs:    []string{"List", "Get", "Catalog", "InstallConfig", "GitInstall", "Check", "Save", "Remove", "Enable", "Probe", "Reload"},
					Label:   "MCP servers",
				},
				Entry: &config.Entry{Noun: "server", Fields: ServerFields()}, Supplies: supply},
			{Key: Lent, Title: "Session servers", About: "Tool servers supplied by another program for one session.", Default: "",
				Internal: true},
			{Key: Bundled, Title: "Extension servers", About: "Your changes to MCP servers that extensions bring.", Default: map[string]any{},
				Internal: true, Custom: true, Domain: &config.Domain{
					Domain:  "mcp",
					Service: mcpv1connect.McpServiceName,
					RPCs:    []string{"List", "Get", "Save", "Enable", "SetFilter", "SaveKey", "Remove"},
					Label:   "MCP servers",
				}, Entry: &config.Entry{Noun: "extension"}},
			{Key: Values, Title: "Values", About: "Values and secrets referenced as ${NAME} in server settings.",
				Help: "An environment variable with the same name overrides the saved value.", Default: map[string]any{}, Custom: true,
				Domain: &config.Domain{
					Domain:  "mcp",
					Service: mcpv1connect.McpServiceName,
					RPCs:    []string{"List", "HasValue", "SetValue", "SaveBearer", "SaveKey"},
					Label:   "MCP servers",
				},
				Entry: &config.Entry{Noun: "value", Fields: []config.Setting{
					{Title: "Value", About: "Value substituted for ${NAME}.", Default: "", Secret: true},
				}}},
			{Key: ReloadConfirm, Title: "Confirm", About: "Confirm before reconnecting servers.",
				Help: "Applies to Reconnect and /reload-mcp. Use /reload-mcp now to skip confirmation.", Default: true},
			{Key: AutoReload, Title: "Follow settings", About: "Reconnect MCP servers when their settings change.",
				Help: "When off, changes wait for Reconnect or /reload-mcp, which preserves the model's prompt cache.", Default: true},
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
	cfg.Register(config.Sections{{
		Key:    Serve,
		Parent: Key,
		Title:  "Serving MCP",
		About:  "Let other programs use this profile through MCP",
		Order:  10,
		Settings: []config.Setting{
			{Key: ServeEnabled, Title: "Answer MCP clients",
				About: "Answer MCP clients at /v1/mcp on the server's address, with the profile's API key.",
				Help: "Send /mcp serve for the address and the key another program connects with. A program sends the key as a bearer " +
					"token in an Authorization header.", Default: false},
			{Key: ServeTools, Title: "Agent tools", About: "Also offer the agent's web, browser, image, skills and speech tools.",
				Help: "A client asks for them with tools=1 in the address, or leaves them out with tools=0.", Default: false},
			{Key: ServeHooks, Title: "Run hooks unasked",
				About: "Run this profile's hooks without asking when a client uses the agent's tools.",
				Help:  "A client asks for it with accept_hooks=1 in the address, or declines it with accept_hooks=0.", Default: false,
				Advanced: true},
		},
	}})
}

// Field group keys inside a server entry, each the key of a nested table of the entry.
const (
	OAuth       = "oauth"
	Sampling    = "sampling"
	Elicitation = "elicitation"
	Identity    = "identity_header"
	Filter      = "tools"
)

// Server entry field keys accessed across packages.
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

// Context lists ${NAME} session variables injected at runtime rather than stored in Values.
var Context = []string{"userHome", "workspaceFolder", "workspaceFolderBasename", "pathSeparator", "/", "INSTALL_DIR"}

// supply reports whether ${NAME} is satisfied by Context variables or saved profile values.
var supply = &config.Supply{
	Has: func(values *config.Config, name string) bool {
		if slices.Contains(Context, name) {
			return true
		}
		kept, _ := values.Get(Values).(map[string]any)
		value, ok := kept[name]
		return ok && value != nil && fmt.Sprint(value) != ""
	},
	Where: "the profile's MCP values, which /mcp value sets",
}

// way indicates whether a field applies to local stdio servers, remote HTTP servers, or both.
type way int

const (
	either way = iota
	local
	reached
)

// Reports whether this field applies to the selected server connection mode.
func (w way) of(remote bool) bool {
	return w == either || w == reached && remote || w == local && !remote
}

// field pairs a config setting with its connection mode and optional subgroup key.
type field struct {
	way     way
	group   string
	setting config.Setting
}

// group defines a field subgroup of a server entry, a nested table of related fields.
type group struct {
	key, title, about string
	way               way
	fields            []config.Setting
}

// Part describes a server field subgroup and builds its prefixed settings.
type Part struct {
	Key, Title, About string
	Fields            func(prefix string) []config.Setting
}

// declared caches the canonical list of server entry fields.
var declared = sync.OnceValue(declare)

// declare defines all server entry fields and subgroups in display order.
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
		config.Setting{Key: Command, Title: "Command", About: "The program that starts the server on the server's computer.", Default: "",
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
	add(reached, "", config.Setting{Key: Auth, Title: "Sign-in", About: "How icebath signs in to the server.", Default: "", Custom: true,
		Domain: &config.Domain{
			Domain:  "mcp",
			Service: mcpv1connect.McpServiceName,
			RPCs:    []string{"List", "Get", "Save", "Login", "Callback", "CancelLogin", "Logout", "SaveBearer", "SaveKey"},
			Label:   "MCP servers",
		}})
	add(either, "",
		config.Setting{Key: Enabled, Title: "On", About: "Connect to this server.", Default: true, Custom: true,
			Domain: &config.Domain{
				Domain:  "mcp",
				Service: mcpv1connect.McpServiceName,
				RPCs:    []string{"List", "Get", "Enable", "Save"},
				Label:   "MCP servers",
			}},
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
				{Key: "note", Title: "Note", About: "Short note about the cost.", Default: ""},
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

// groups returns the server field subgroups in the order they are declared.
func groups() []group {
	return []group{
		{Filter, "Resources and prompts", "Access to server resources and prompts", either, []config.Setting{
			{Key: "resources", Title: "Resources", About: "Let the agent read the resources the server offers.", Default: true},
			{Key: "prompts", Title: "Prompts", About: "Let the agent use the prompts the server offers.", Default: true},
			{Key: Include, Title: "Include", About: "Tools available to the agent.", Default: []string{}, Custom: true,
				Domain: &config.Domain{
					Domain:  "mcp",
					Service: mcpv1connect.McpServiceName,
					RPCs:    []string{"List", "Get", "Probe", "SetFilter", "Save"},
					Label:   "MCP servers",
				}},
			{Key: Exclude, Title: "Exclude", About: "Tools excluded from the agent.", Default: []string{}, Custom: true,
				Domain: &config.Domain{
					Domain:  "mcp",
					Service: mcpv1connect.McpServiceName,
					RPCs:    []string{"List", "Get", "Probe", "SetFilter", "Save"},
					Label:   "MCP servers",
				}},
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
			{Key: "max_tool_rounds", Title: "Rounds", About: "Maximum consecutive tool calls before requiring a text reply.",
				Help:    "Resets on any text reply; 0 disables tool calls. Exceeding this limit returns an error to the server.",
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
		{Identity, "Identity", "Header identifying the caller to the server", either, []config.Setting{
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
			{Key: "issuer", Title: "Issuer", About: "Address of the sign-in server the client belongs to.",
				Help: "Leave empty to sign in where the MCP server sends you.", Default: "", Empty: true},
			{Key: "scope", Title: "Scopes", About: "The permissions icebath asks for, separated by spaces.", Default: ""},
			{Key: "flow", Title: "Approval", About: "Where you approve icebath.", Default: "browser", Options: config.Options(
				config.Option{Value: "browser", Title: "Browser", About: "In a web browser that returns to icebath"},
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
					config.Option{Value: "native", Title: "Native", About: "An installed program"},
					config.Option{Value: "web", Title: "Web", About: "A site on the web"},
				)},
			{Key: "user_agent", Title: "User agent", About: "User-Agent header for sign-in requests.",
				Help: "Leave empty to use icebath's default User-Agent.", Default: "", Empty: true},
			{Key: "client_metadata_url", Title: "Metadata", About: "Client metadata document URL.",
				Default: mcp.CIMDURL},
			{Key: "cimd", Title: "Use metadata", About: "Register using the client metadata document.", Default: true},
			{Key: "timeout", Title: "Timeout", About: "Approval prompt timeout.", Default: 5 * time.Minute,
				Min: config.Bound(time.Second)},
		}},
	}
}

// ServerField returns the field definition for key (e.g. "sampling.timeout"), or a bare setting if unknown.
func ServerField(key string) config.Setting {
	for _, f := range declared() {
		if f.setting.Key == key && f.group == "" || f.group != "" && f.group+"."+f.setting.Key == key {
			return f.setting
		}
	}
	return config.Setting{Key: key}
}

// ServerFields returns all server entry fields across both connection modes with subgroup prefixes applied.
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

// Fields returns top-level server settings for the selected connection mode, prefixed by prefix.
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

// Parts returns the field subgroups applicable to the selected connection mode.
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

// Only returns the field and subgroup keys of a server entry that belong to one connection method alone: the remote one when remote is
// true, the local one otherwise. A server that moves to the other method drops them.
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
