package config

const (
	Key = "bot_desktop"
	// Automatically start a local headless desktop on Linux when a tool needs a screen.
	AutoStart = Key + ".auto_start"
	// Screen resolution (width x height).
	Geometry = Key + ".geometry"
	// Inactivity timeout in minutes before stopping the desktop (0 or less disables auto-stop).
	IdleStop = Key + ".idle_stop_minutes"
	// Minimum free memory in MB required to start the desktop (0 disables the check).
	MinFreeMemory = Key + ".min_free_memory_mb"
	// Execution target: automatic (match command sandbox), inside sandbox, or local host.
	Placement = Key + ".placement"
)

// Placement options.
const (
	Auto     = "auto"
	Terminal = "terminal"
	Gateway  = "gateway"
)

// Fallback defaults for non-numeric config values.
const (
	DefaultGeometry      = "1440x900"
	DefaultIdleStop      = 30
	DefaultMinFreeMemory = 1536
)
