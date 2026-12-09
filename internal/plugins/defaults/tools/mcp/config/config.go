package config

import (
	"time"

	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

// ConnectWait is the default limit on a server's first connection.
const ConnectWait = 60 * time.Second

// KeepaliveLeast is the keepalive floor for a server entry.
const KeepaliveLeast = 5 * time.Second

// CostUnit is the default cost unit for a server's tools.
const CostUnit = "credits"

const (
	Key = toolsconfig.Key + ".mcp"
	// Servers the agent connects to, by name
	Servers = Key + ".servers"
	// Key of the servers a program lent one session, such as those a code editor hands the sessions it follows: kept among the session's
	// own settings, while the servers, with the secrets the program handed them, are held apart for as long as the program holds them,
	// and connected for the sessions that keep their key alone
	Lent = Key + ".lent"
	// Values server settings name as ${NAME}, by name
	Values = Key + ".env"
	// Folder of catalog manifests used in place of the built-in catalog
	CatalogDir = Key + ".catalog_dir"
	// Servers connecting at the same time
	DiscoveryConcurrency = Key + ".discovery_concurrency"
	// Seconds a turn waits for servers to connect, and a one-shot query
	DiscoveryTimeout   = Key + ".discovery_timeout"
	SingleQueryTimeout = Key + ".single_query_discovery_timeout"
	// Seconds one call of a server's tool may run when the server sets no timeout of its own
	ToolTimeout = Key + ".tool_call_timeout"
	// Whether /reload-mcp asks before reconnecting the servers
	ReloadConfirm = Key + ".reload_confirm"
	// Whether a change of the servers settings reconnects the servers it touches at once, rather than waiting for Reconnect or /reload-mcp
	AutoReload = Key + ".auto_reload"
)

// Helper task that answers the sampling requests of servers
const Task = "mcp"
