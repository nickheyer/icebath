package config

import toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"

const (
	Key = toolsconfig.Key + ".lsp"
	// Enables language server checks on edited files.
	Enabled = Key + ".enabled"
	// Diagnostic wait depth after an edit (file or full).
	WaitMode = Key + ".wait_mode"
	// Timeout waiting for diagnostics after an edit.
	WaitTimeout = Key + ".wait_timeout"
	// Startup timeout for cold language servers when longer than WaitTimeout.
	WarmupTimeout = Key + ".warmup_timeout"
	// Delay before retrying a failed language server; zero disables retries.
	BrokenRetry = Key + ".broken_retry_seconds"
	// ExcludeRoots lists glob patterns for folders where servers never run.
	ExcludeRoots = Key + ".exclude_roots"
	// Automatically installs missing language servers when first needed.
	InstallWhenNeeded = Key + ".install_when_needed"
	// Node package manager (npm, pnpm, or yarn) for installing Node-based servers.
	PackageManager = Key + ".package_manager"
	// Duration before stopping an idle language server.
	IdleTimeout = Key + ".idle_timeout"
	// Per-server overrides and custom server definitions.
	Servers = Key + ".servers"
	// Directory containing the PowerShellEditorServices bundle.
	PowerShellBundle = Key + ".powershell_bundle"
)

// Field keys within a server configuration entry.
const (
	Command     = "command"
	Extensions  = "extensions"
	RootMarkers = "root_markers"
	LanguageID  = "language_id"
	Description = "description"
	Env         = "env"
	Init        = "initialization_options"
	Disabled    = "disabled"
)

// Server status strings every answer about a language server uses.
const (
	Running      = "Running"
	Installed    = "Installed"
	NotInstalled = "Not installed"
	Off          = "Off"
	Failed       = "Failed"
)

// WaitMode values and display titles.
const (
	WaitDocument      = "document"
	WaitFull          = "full"
	WaitDocumentTitle = "File"
	WaitFullTitle     = "Full"
)
