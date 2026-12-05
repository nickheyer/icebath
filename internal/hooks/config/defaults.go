package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Hooks",
		About: "Custom commands triggered by agent events",
		Group: config.GroupAbilities,
		Order: 80,
		Settings: []config.Setting{
			{Key: CallbackTimeout, Title: "Plugin timeout", About: "Maximum time for a plugin hook to run.", Default: 30 * time.Second,
				Empty: true, Min: config.Bound(0), Max: config.Bound(10 * time.Minute), DefaultBelow: true, Advanced: true},
			{Key: StreamReasoning, Title: "Share reasoning", About: "Send streamed model reasoning to hooks.", Default: false,
				Advanced: true},
			{Key: PayloadMaxChars, Title: "Data limit", About: "Maximum characters from each request and reply passed to hooks.",
				Help: "Leave empty for no limit.", Default: 0, Empty: true, Counts: "characters", Least: config.Num(1000),
				Env: []string{"ICEBATH_PLUGIN_PAYLOAD_MAX_CHARS"}, Advanced: true},
		},
	}, {
		Key:    SpillKey,
		Parent: Key,
		Title:  "Long output",
		About:  "Storage and previews for large hook results",
		Order:  20,
		Settings: []config.Setting{
			{Key: SpillEnabled, Title: "File output", About: "Save long output from hooks and plugins to a file and keep a preview.", Default: true},
			{Key: SpillMaxChars, Title: "Size limit", About: "Output length that triggers saving to a file.", Default: 10000,
				Counts: "characters", Least: config.Num(1), Advanced: true},
			{Key: SpillPreviewHead, Title: "Preview start", About: "Characters to preview from the start of saved output.", Default: 500,
				Counts: "characters", Least: config.Num(0), Advanced: true},
			{Key: SpillPreviewTail, Title: "Preview end", About: "Characters to preview from the end of saved output.", Default: 500,
				Counts: "characters", Least: config.Num(0), Advanced: true},
			{Key: SpillDirectory, Title: "Folder", About: "Folder for saved hook output.", Default: "hook_outputs", Advanced: true,
				Path: &config.Path{Kind: config.PathFolder, InProfile: true}},
		},
	}})
}
