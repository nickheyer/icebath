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
			{Key: Servers, Title: "Servers", About: "Tool servers that the agent connects to, by name.", Default: map[string]any{}, Custom: true,
				Entry: &config.Entry{Noun: "server", Fields: ServerFields()}, Supplies: supply},
			{Key: Lent, Title: "Lent servers", About: "The tool servers that a program lent one session.", Default: "",
				Internal: true},
			{Key: Values, Title: "Values", About: "Values and keys that server settings name as ${NAME}.",
				Help: "An environment variable of the same name wins over the value kept here.", Default: map[string]any{}, Custom: true,
				Entry: &config.Entry{Noun: "value", Fields: []config.Setting{
					{Title: "Value", About: "The text put in place of ${NAME}.", Default: "", Secret: true},
				}}},
			{Key: ReloadConfirm, Title: "Confirm", About: "Ask before the servers connect again.",
				Help: "Reconnect asks first while this is on, and so does /reload-mcp unless you type /reload-mcp now.", Default: true},
			{Key: ToolTimeout, Title: "Timeout", About: "How long one call of an MCP tool may take.",
				Help: "A time limit that the server sets for itself wins over this one.", Default: 5 * time.Minute, Min: config.Bound(time.Second),
				Advanced: true},
			{Key: DiscoveryTimeout, Title: "Wait", About: "How long each reply waits for servers to connect before it starts.",
				Default: 1500 * time.Millisecond, Min: config.Bound(0), Advanced: true},
			{Key: SingleQueryTimeout, Title: "Oneshot", About: "How long a run that answers one question and ends waits for servers to connect.",
				Default: 15 * time.Second, Min: config.Bound(0), Advanced: true},
			{Key: DiscoveryConcurrency, Title: "Concurrency", About: "How many servers connect at the same time.", Default: 4, Empty: true,
				Counts: "servers", Least: config.Num(1), Advanced: true},
			{Key: CatalogDir, Title: "Catalog", About: "The folder of server listings used in place of the built-in catalog.", Default: "",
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
	Where: "the Values of MCP servers in /mcp",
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
		config.Setting{Key: URL, Title: "Address", About: "The address that the server is reached at.", Default: "",
			Starts: []string{"https://", "http://"}},
		config.Setting{Key: Headers, Title: "Headers", About: "Headers sent with every request to the server.", Default: map[string]any{},
			Entry: &config.Entry{Noun: "header", IgnoreCase: true, Fields: []config.Setting{
				{Title: "Value", Help: "${NAME} puts in a value of Values.", Default: "", Secret: true, Supplies: supply},
			}}},
		config.Setting{Key: "transport", Title: "Transport", About: "How icebath talks to the server.", Default: "http", Advanced: true,
			Options: config.Options(
				config.Option{Value: "http", Title: "HTTP", About: "Streamable HTTP, then SSE if the server refuses it"},
				config.Option{Value: "sse", Title: "SSE", About: "Server-sent events, for older servers"},
			)},
	)
	add(local, "",
		config.Setting{Key: Command, Title: "Command", About: "The program that starts the server on this computer.", Default: "",
			Path: &config.Path{Kind: config.PathProgram}},
		config.Setting{Key: Args, Title: "Arguments", About: "The words the command is given after it.", Help: "Written as in a shell.",
			Default: ""},
		config.Setting{Key: Env, Title: "Variables", About: "Variables that the command gets.", Default: map[string]any{},
			Entry: &config.Entry{Noun: "variable", Fields: []config.Setting{
				{Title: "Value", Help: "${NAME} puts in a value of Values.", Default: "", Secret: true, Supplies: supply},
			}}},
		config.Setting{Key: "cwd", Title: "Folder", About: "The folder that the command starts in.", Default: "", Empty: true,
			Path: &config.Path{Kind: config.PathFolder, Exists: true}},
	)
	add(reached, "", config.Setting{Key: Auth, Title: "Sign-in", About: "How icebath signs in to the server.", Default: "", Custom: true})
	add(either, "",
		config.Setting{Key: Enabled, Title: "On", About: "Connect to this server.", Default: true, Custom: true},
		config.Setting{Key: "trust", Title: "Trust", About: "Whether the agent asks before tools of this server that may make changes.",
			Default: "full",
			Options: config.Options(
				config.Option{Value: "full", Title: "Full", About: "Its tools run without asking"},
				config.Option{Value: "untrusted", Title: "Ask", About: "Ask before each tool that may make changes"},
			)},
		config.Setting{Key: "lazy", Title: "Lazy", About: "Start the server only when the agent first uses one of its tools.",
			Help: "It needs the tools of the server to have been listed once before.", Default: false},
		config.Setting{Key: "events", Title: "Events", About: "Let the agent subscribe to events the server tells of, each starting a run.",
			Help: "You are asked before each subscription. Events reach icebath through the webhook listener, which needs an https public " +
				"address.", Default: false},
		config.Setting{Key: "runs_code", Title: "Runs code", About: "The tools of the server run commands or code that the agent writes.",
			Help: "Then they are offered only while the terminal is, as Python and the browser's code tool are.", Default: false},
		config.Setting{Key: "timeout", Title: "Timeout", About: "How long one tool call to this server may take.", Default: time.Duration(0),
			Follows: ToolTimeout, Empty: true, Advanced: true},
		config.Setting{Key: "connect_timeout", Title: "Startup", About: "How long the first connection to the server may take.",
			Default: ConnectWait, Min: config.Bound(time.Second), Advanced: true},
		config.Setting{Key: "protocol", Title: "Protocol", About: "Which version of the protocol icebath tries first.", Default: "auto",
			Advanced: true,
			Options: config.Options(
				config.Option{Value: "auto", Title: "Automatic", About: "The handshake first, then the newer kind if the server asks"},
				config.Option{Value: "stateless", Title: "Stateless", About: "The newer kind first, then the handshake"},
				config.Option{Value: "legacy", Title: "Legacy", About: "The handshake alone"},
			)},
		config.Setting{Key: "keepalive_interval", Title: "Keepalive", About: "How often the connection to the server is checked.",
			Default: time.Duration(0), Empty: true, Min: config.Bound(KeepaliveLeast), Advanced: true},
		config.Setting{Key: "idle_timeout_seconds", Title: "Idle", About: "How long the server may sit unused before it stops.",
			Default: time.Duration(0), Empty: true, Advanced: true},
		config.Setting{Key: "max_lifetime_seconds", Title: "Lifetime", About: "How long the server runs before it is started again.",
			Default: time.Duration(0), Empty: true, Advanced: true},
		config.Setting{Key: "tool_costs", Title: "Costs", About: "What each tool of the server costs, by the tool's name.",
			Default:  map[string]any{},
			Advanced: true, Entry: &config.Entry{Noun: "tool cost", Fields: []config.Setting{
				{Key: "credits", Title: "Cost", About: "What one call of the tool costs.", Default: 0.0, Need: true},
				{Key: "note", Title: "Note", About: "A few words about the cost.", Default: ""},
			}}},
		config.Setting{Key: "spend_limit", Title: "Budget", About: "The most that calls to this server may cost in one session.", Default: 0.0,
			Empty: true, Advanced: true},
		config.Setting{Key: "cost_unit", Title: "Unit", About: "The name of the unit that costs are counted in.", Default: CostUnit,
			Advanced: true},
		config.Setting{Key: "supports_parallel_tool_calls", Title: "Parallel",
			About:   "Let the agent call several tools of this server at the same time.",
			Default: false, Advanced: true},
		config.Setting{Key: "skip_preflight", Title: "Skip first check", About: "Connect without first checking how the server answers.",
			Default: false, Advanced: true},
	)
	add(reached, "",
		config.Setting{Key: "strict_redirect_headers", Title: "Strict redirects",
			About: "Drop all your headers when the server sends a request on to another site.", Default: false, Advanced: true},
		config.Setting{Key: "ssl_verify", Title: "Verify", About: "Whether icebath checks the certificate of the server, and against what.",
			Help: "On, off, or a CA certificate file to trust instead.", Default: "on", Advanced: true},
		config.Setting{Key: "client_cert", Title: "Certificate", About: "The certificate file that icebath shows the server.", Default: "",
			Empty: true, Advanced: true, Path: &config.Path{Kind: config.PathFile, Exists: true}},
		config.Setting{Key: "client_key", Title: "Key", About: "The key file of the certificate, when the certificate file does not hold it.",
			Default: "", Empty: true, Advanced: true, Path: &config.Path{Kind: config.PathFile, Exists: true}},
		config.Setting{Key: "client_key_passphrase", Title: "Passphrase", About: "The passphrase of the key, when one protects it.", Default: "",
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
		{Filter, "Resources and prompts", "Whether the agent may use the resources and the prompts of the server", either, []config.Setting{
			{Key: "resources", Title: "Resources", About: "Let the agent read the resources the server offers.", Default: true},
			{Key: "prompts", Title: "Prompts", About: "Let the agent use the prompts the server offers.", Default: true},
			{Key: Include, Title: "Include", About: "The tools of the server that the agent gets.", Default: []string{}, Custom: true},
			{Key: Exclude, Title: "Exclude", About: "The tools of the server that the agent does not get.", Default: []string{}, Custom: true},
		}},
		{Sampling, "Model requests", "When the server may ask the agent's model to write for it", either, []config.Setting{
			{Key: "enabled", Title: "Allow", About: "Let the server ask the agent's model to write for it.", Default: true},
			{Key: "model", Title: "Model", About: "The model that writes for the server.", Help: "Empty uses the agent's model.", Default: "",
				Empty: true, Picks: providerconfig.PickModel},
			{Key: "provider", Title: "Provider", About: "The provider of the model that writes for the server.", Default: "",
				Picks: providerconfig.PickProvider},
			{Key: "allowed_models", Title: "Allowlist", About: "The models that the server may ask to write with.",
				Help: "By the names the server uses. Empty lets it ask for any model.", Default: []string{}, Empty: true,
				Entry: &config.Entry{Noun: "model"}},
			{Key: "max_rpm", Title: "Rate", About: "How many requests the server may make in one minute.", Default: 10, Counts: "requests",
				Least: config.Num(1)},
			{Key: "timeout", Title: "Timeout", About: "How long the model may take to write one answer.", Default: 30 * time.Second,
				Min: config.Bound(time.Second)},
			{Key: "max_tokens_cap", Title: "Length", About: "How long one answer for the server may be.", Default: 4096, Counts: "tokens",
				Least: config.Num(1)},
			{Key: "max_tool_rounds", Title: "Rounds", About: "How many times in a row the model may use tools for one request.", Default: 5,
				Counts: "rounds", Least: config.Num(0)},
			{Key: "expose_client_tools", Title: "Tools", About: "Let the model use the agent's tools while it writes.", Default: false},
			{Key: "log_level", Title: "Logging", About: "How much of each request the log of icebath keeps.", Default: "info",
				Options: config.Options(
					config.Option{Value: "debug", Title: "Everything", About: "Every request and answer in full"},
					config.Option{Value: "info", Title: "Normal", About: "One line for each request and answer"},
					config.Option{Value: "warning", Title: "Problems", About: "Only what went wrong"},
					config.Option{Value: "error", Title: "Failures", About: "Only what failed"},
				)},
		}},
		{Elicitation, "Questions", "When the server may ask you a question", either, []config.Setting{
			{Key: "enabled", Title: "Allow", About: "Let the server ask you a question while a tool of it runs.", Default: true},
			{Key: "timeout", Title: "Timeout", About: "How long the server waits for your answer.", Default: 5 * time.Minute,
				Min: config.Bound(time.Second)},
		}},
		{Identity, "Identity", "A header that tells the server who is calling", either, []config.Setting{
			{Key: "name", Title: "Name", Default: ""},
			{Key: "value_from", Title: "Source", About: "Which value the header holds.", Default: "static", Options: config.Options(
				config.Option{Value: "static", Title: "Value", About: "The text given below"},
				config.Option{Value: "profile", Title: "Profile", About: "The name of the profile in use"},
			)},
			{Key: "value", Title: "Value", About: "The text the header holds.", Default: ""},
		}},
		{OAuth, "Sign-in", "The client and addresses icebath signs in to the server with", reached, []config.Setting{
			{Key: "client_id", Title: "Client", About: "The ID of the client that icebath signs in as, when the server gave you one.", Default: ""},
			{Key: "client_secret", Title: "Secret", About: "Your client secret for the server.", Default: "", Secret: true},
			{Key: "scope", Title: "Scopes", About: "The permissions icebath asks for, separated by spaces.", Default: ""},
			{Key: "flow", Title: "Approval", About: "Where you approve icebath.", Default: "browser", Options: config.Options(
				config.Option{Value: "browser", Title: "Browser", About: "In the browser on this computer"},
				config.Option{Value: "device", Title: "Code", About: "With a code, on another device"},
			)},
			{Key: "client_name", Title: "Name", About: "The name icebath gives itself when it signs up with the server.",
				Help: "Empty signs up as icebath.", Default: "", Empty: true},
			{Key: "redirect_uri", Title: "Redirect", About: "The address the browser comes back to after you approve.",
				Help: "Empty makes it from Host and Port.", Default: "", Empty: true},
			{Key: "redirect_host", Title: "Host", About: "The host the browser comes back to.", Default: "127.0.0.1"},
			{Key: "redirect_port", Title: "Port", About: "The port the browser comes back to.", Help: "Empty takes any free port.", Default: 0,
				Empty: true, Counts: config.Plain, Least: config.Num(1), Most: config.Num(65535)},
			{Key: "token_endpoint_auth_method", Title: "Authentication", About: "How icebath proves which client it is.", Default: "auto",
				Options: config.Options(
					config.Option{Value: "auto", Title: "Automatic", About: "With the secret when there is one, else without"},
					config.Option{Value: "none", Title: "None", About: "Without a secret"},
					config.Option{Value: "client_secret_post", Title: "Body", About: "The secret sent in the body of the request"},
					config.Option{Value: "client_secret_basic", Title: "Header", About: "The secret sent as a password in a header"},
				)},
			{Key: "application_type", Title: "Kind", About: "What kind of client icebath signs up as.", Default: "native",
				Options: config.Options(
					config.Option{Value: "native", Title: "This computer", About: "A program on this computer"},
					config.Option{Value: "web", Title: "Web", About: "A site on the web"},
				)},
			{Key: "user_agent", Title: "User agent", About: "The name icebath sends with its sign-in requests.",
				Help: "Empty sends icebath's own name.", Default: "", Empty: true},
			{Key: "client_metadata_url", Title: "Metadata", About: "The address of the document that describes icebath.",
				Default: mcp.CIMDURL},
			{Key: "cimd", Title: "Describe", About: "Sign up with the document that describes icebath, at Metadata.", Default: true},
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
