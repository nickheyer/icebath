package config

// Settings each profile has for NeMo Relay, the runtime whose plugins of the person's see and may change what the agent does
const (
	Key = "nemo_relay"
	// Relay runs for the profile's sessions: off until a person turns it on, which installs its runtime
	Enabled = Key + ".enabled"
	// The plugins.toml the plugins are set up in, the profile's own when empty
	PluginsFile = Key + ".plugins_file"
	// Plugins of the file kept off for the profile, by their kind
	Off = Key + ".off"
	// Longest one step of the scopes may take before the agent goes on without it
	ScopeTimeout = Key + ".scope_timeout"
	// Longest the plugins may hold one tool call or model request before it goes ahead without them
	PluginTimeout = Key + ".plugin_timeout"
	// A session starts a new segment once its context is compacted, and after this many of the person's messages
	RotateOnCompaction = Key + ".rotate_on_compaction"
	SegmentLength      = Key + ".segment_length"
)

// Name of the plugin: its runner service, its screen, its slash word and the Python set of its runtime
const (
	Name    = "nemorelay"
	Service = "nemo-relay"
	Extra   = "nemo-relay"
)

// Folder of a profile holding its plugins.toml, the file's name, and the log of its runtime under the profile's logs
const (
	Folder  = "nemo-relay"
	File    = "plugins.toml"
	LogName = "nemo-relay.log"
)

// Version of nemo_relay the pinned set installs, which the runtime must report
const Version = "0.11.0"
