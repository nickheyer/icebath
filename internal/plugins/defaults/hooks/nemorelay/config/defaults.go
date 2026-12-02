package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "NeMo Relay",
		About: "Plugins of yours that watch and change what the agent does",
		Group: config.GroupSessions,
		Order: 75,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Use plugins", About: "Run your NeMo Relay plugins on every prompt, reply and tool call.",
				Help: "They are code you choose, which sees and can change all of it. Turning it on installs the runtime first.", Default: false,
				Slash: Name},
			{Key: PluginsFile, Title: "Plugins file", About: "The plugins.toml file your plugins are set up in.",
				Help:    "Empty uses plugins.toml in the nemo-relay folder of this profile. The system file of NeMo Relay is read as well.",
				Default: "", Zero: "This profile's file", Path: &config.Path{Kind: config.PathFile},
				Env: []string{"ICEBATH_NEMO_RELAY_PLUGINS_TOML"}},
			{Key: Off, Title: "Plugins kept off", About: "Plugins of the file that stay off for this profile.", Default: []string{},
				Help: "A component by its kind, a dynamic plugin by its id. NeMo Relay starts again as this changes, and is not used while it " +
					"holds one of them.", Zero: "None", Entry: &config.Entry{Noun: "plugin"}},
			{Key: ScopeTimeout, Title: "Step time limit", About: "How long recording one step may take before the agent goes on without it.",
				Default: 10 * time.Second, Min: config.Bound(time.Second), Advanced: true},
			{Key: PluginTimeout, Title: "Plugin wait limit",
				About:   "How long plugins may hold a tool call or model request before it goes on without them.",
				Default: 2 * time.Minute, Min: config.Bound(time.Second), Advanced: true},
			{Key: RotateOnCompaction, Title: "New segment on compaction",
				About: "Start a new segment of a session once the session is compacted.", Default: false, Advanced: true},
			{Key: SegmentLength, Title: "Segment length", About: "How many of your messages one segment of a session holds.", Default: 0,
				Zero: "No limit", Counts: "messages", Least: config.Num(0), Advanced: true},
		},
	}})
}
