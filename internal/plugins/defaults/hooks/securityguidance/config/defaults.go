package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
)

// Registers the settings of security guidance, the rules a person may leave out being those rules gives
func Register(cfg *config.Config, rules func() []config.Option) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Security guidance",
		About: "Detect dangerous patterns in generated code",
		Group: config.GroupSafety,
		Order: 60,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Dangerous code", About: "Send guidance to the agent when it writes a known dangerous code pattern.",
				Help: "Set SECURITY_GUIDANCE_DISABLE=1 to disable.", Default: true},
			{Key: Mode, Title: "Response", About: "How to handle edits containing dangerous patterns.",
				Help: "SECURITY_GUIDANCE_BLOCK=1 blocks all matching writes regardless of this setting.", Default: "warn", Options: config.Options(
					config.Option{Value: "warn", Title: "Warn", About: "Allow the write and send guidance"},
					config.Option{Value: "first", Title: "Block once", About: "Block the first write to each file; allow an identical retry"},
					config.Option{Value: "block", Title: "Block", About: "Block every matching write and send guidance"},
				)},
			{Key: Repeat, Title: "Repeat warnings", About: "Warn on every match instead of once per file per session.",
				Default: false},
			{Key: RulesOff, Title: "Disabled rules", About: "Rules to exclude from checks.", Default: []string{}, Options: rules,
				Advanced: true},
			{Key: MaxSize, Title: "Scan size limit", About: "Skip scanning writes larger than this.", Default: 256 << 10,
				Counts: config.Bytes, Least: config.Num(1024), Advanced: true},
		},
	}})
}
