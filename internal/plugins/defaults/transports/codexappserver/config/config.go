package config

// Configuration keys for the Codex app transport.
const (
	Key = "codex_app"
	// Path to the codex binary; resolved via the package manager when empty.
	Program = Key + ".program"
	// Automatically install Codex through the package manager when missing.
	Install = Key + ".install"
	// Directory for Codex threads and settings; defaults to CODEX_HOME or ~/.codex when empty.
	Folder = Key + ".folder"
	// Authentication source: provider account managed by icebath or Codex's own account.
	SignIn = Key + ".signin"
	// Command sandbox mode and network access flag.
	Sandbox = Key + ".sandbox"
	Network = Key + ".network"
	// Approval policy for actions outside the sandbox.
	Asks = Key + ".asks"
	// Session tools exposed alongside Codex built-in tools.
	Tools = Key + ".tools"
	// Runtime responsible for profile MCP servers.
	Servers = Key + ".servers"
	// Compaction policy for long threads.
	Compaction = Key + ".compaction"
	// Reasoning summary verbosity streamed by Codex.
	Summary = Key + ".summary"
	// Built-in Codex web search mode.
	Search = Key + ".search"
	// Maximum silence duration before aborting an active turn.
	Silence = Key + ".silence"
	// Idle timeout before terminating an unused app server.
	Idle = Key + ".idle"
)

// Sign-in source options.
const (
	ByIcebath = "icebath"
	ByCodex   = "codex"
)

// Codex sandbox mode options.
const (
	ReadOnly   = "read-only"
	Workspace  = "workspace-write"
	FullAccess = "danger-full-access"
)

// Codex approval policy options.
const (
	OnRequest = "on-request"
	Untrusted = "untrusted"
	Never     = "never"
)

// Session tool exposure modes.
const (
	Beside = "beside"
	All    = "all"
	None   = "none"
)

// Profile MCP server delegation modes.
const (
	ServersCodex   = "codex"
	ServersIcebath = "icebath"
	ServersOff     = "off"
)

// Thread compaction policy options.
const (
	ByItself = "codex"
	Early    = "early"
	Off      = "off"
)

// Reasoning summary verbosity options.
const (
	SummaryAuto     = "auto"
	SummaryConcise  = "concise"
	SummaryDetailed = "detailed"
	SummaryNone     = "none"
)

// Codex web search mode options.
const (
	SearchOff    = "disabled"
	SearchCached = "cached"
	SearchLive   = "live"
)

// Binary and package name for Codex.
const Name = "codex"

// Session model-config key storing the bound Codex thread metadata.
const ThreadKey = "codex_thread"

// Log filename inside the profile log directory for app server stderr output.
const LogName = "codex-app.log"

// Profile subdirectory and index filename tracking bound Codex threads for cleanup.
const (
	Kept      = "codex-app"
	IndexName = "threads.json"
)

// Screen key for the Codex app UI page.
const Screen = "codexapp"
