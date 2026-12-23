package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{Key: Key, Parent: speechconfig.TTS, Title: "Microsoft Edge", About: "Free voices from Microsoft Edge, no API key needed",
		Order: 10, Settings: []config.Setting{
			{Key: Voice, Title: "Voice", About: "Edge voice to use.", Help: "Leave empty to use the first Edge voice for your language.",
				Default: "", Empty: true},
			{Key: Speed, Title: "Speed", About: "Speech speed multiplier.", Help: "1 is normal speed.",
				Default: 0.0, Empty: true, Follows: speechconfig.Speed, Least: config.Num(0.1)},
			{Key: MaxTextLength, Title: "Text limit", About: "Maximum characters per Edge request.", Help: "Longer text is split into several requests.",
				Default: DefaultLimit, Counts: "characters", Least: config.Num(1), Advanced: true},
		}}})
}
