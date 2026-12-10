package config

// Configuration keys for per-profile NeMo Relay plugin runtimes.
const (
	Key = "nemo_relay"
	// Enables NeMo Relay for the profile and triggers runtime installation.
	Enabled = Key + ".enabled"
	// Path to plugins.toml; defaults to the profile directory.
	PluginsFile = Key + ".plugins_file"
	// Plugin kinds or IDs disabled for this profile.
	Off = Key + ".off"
	// Maximum wait for scope recording hooks before continuing.
	ScopeTimeout = Key + ".scope_timeout"
	// Maximum wait for plugins handling a tool call or model request.
	PluginTimeout = Key + ".plugin_timeout"
	// Session rotation controls on compaction and user message count.
	RotateOnCompaction = Key + ".rotate_on_compaction"
	SegmentLength      = Key + ".segment_length"
)

// Plugin identifier constants.
const (
	Name    = "nemorelay"
	Service = "nemo-relay"
	Extra   = "nemo-relay"
)

// Profile-relative file and log paths.
const (
	Folder  = "nemo-relay"
	File    = "plugins.toml"
	LogName = "nemo-relay.log"
)

// Version is the pinned nemo_relay package version.
const Version = "0.11.0"
