package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
)

// Registers the settings of security guidance, the rules a person may leave out being those rules gives
func Register(cfg *config.Config, rules func() []config.Option) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Security guidance",
		About: "Warn the agent of dangerous code it writes",
		Group: config.GroupSafety,
		Order: 60,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Warn of dangerous code", About: "Hand the agent guidance when a file it writes holds a known dangerous pattern.",
				Help:    "Such as eval of input, shell commands built from strings or pickle loads. SECURITY_GUIDANCE_DISABLE=1 turns it off.",
				Default: true},
			{Key: Mode, Title: "On a dangerous write", About: "What happens to a write that brings a dangerous pattern into a file.",
				Help: "SECURITY_GUIDANCE_BLOCK=1 refuses every such write whatever is chosen here.", Default: "warn", Options: config.Options(
					config.Option{Value: "warn", Title: "Warn", About: "The write goes through, and the agent reads the guidance"},
					config.Option{Value: "first", Title: "Refuse once", About: "The first such write of a file is refused, the same write again goes"},
					config.Option{Value: "block", Title: "Refuse", About: "Every such write is refused with the guidance"},
				)},
			{Key: Repeat, Title: "Warn every time", About: "Warn of a pattern each time it is written rather than once per file in a session.",
				Default: false},
			{Key: RulesOff, Title: "Patterns left out", About: "Patterns of dangerous code that never warn.", Default: []string{}, Options: rules,
				Advanced: true},
			{Key: MaxSize, Title: "Largest text checked", About: "Writes larger than this are not checked for patterns.", Default: 256 << 10,
				Counts: config.Bytes, Least: config.Num(1024), Advanced: true},
		},
	}})
}
