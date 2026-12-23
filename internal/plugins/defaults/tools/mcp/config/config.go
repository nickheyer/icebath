package config

import (
	"time"

	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
)

// ConnectWait is the default limit on a server's first connection.
const ConnectWait = 60 * time.Second

// KeepaliveLeast is the keepalive floor for a server entry.
const KeepaliveLeast = 5 * time.Second

// CostUnit is the default cost unit for a server's tools.
const CostUnit = "credits"

const (
	Key = toolsconfig.Key + ".mcp"
	// Configured MCP servers keyed by name.
	Servers = Key + ".servers"
	// The profile's changes to MCP servers extensions bring, keyed by extension and then server name: each holds only the fields the person
	// changed, laid over the package's settings, so the server keeps following the extension.
	Bundled = Key + ".bundled"
	// Session config key referencing transient servers lent by an external host (e.g., an editor).
	Lent = Key + ".lent"
	// Named secret and environment values referenced as ${NAME} in server settings.
	Values = Key + ".env"
	// Directory containing replacement catalog manifests.
	CatalogDir = Key + ".catalog_dir"
	// Maximum concurrent server connection attempts.
	DiscoveryConcurrency = Key + ".discovery_concurrency"
	// Connection discovery timeouts for standard turns and single-query runs.
	DiscoveryTimeout   = Key + ".discovery_timeout"
	SingleQueryTimeout = Key + ".single_query_discovery_timeout"
	// Default tool call timeout when a server does not specify one.
	ToolTimeout = Key + ".tool_call_timeout"
	// Whether /reload-mcp prompts for confirmation before reconnecting servers.
	ReloadConfirm = Key + ".reload_confirm"
	// Whether server config changes automatically reconnect affected servers.
	AutoReload = Key + ".auto_reload"
	// Section of the MCP endpoint other programs reach on the server's own listener.
	Serve = Key + ".serve"
	// Whether the profile answers MCP clients at /v1/mcp.
	ServeEnabled = Serve + ".enabled"
	// Whether a session of the endpoint gets the agent's tools besides the chat app tools, unless the client asks otherwise.
	ServeTools = Serve + ".tools"
	// Whether a session of the endpoint that gets the agent's tools runs the profile's hooks without asking, unless the client asks
	// otherwise.
	ServeHooks = Serve + ".accept_hooks"
)

// Auxiliary task name for MCP sampling requests.
const Task = "mcp"
