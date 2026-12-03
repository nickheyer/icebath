package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{Key: Key, Parent: speechconfig.TTS, Title: "Microsoft Edge", About: "Free voices from Microsoft Edge, no API key needed",
		Order: 10, Settings: []config.Setting{
			{Key: Voice, Title: "Voice", About: "The Edge voice that speaks.", Default: DefaultVoice},
			{Key: Speed, Title: "Speed", About: "The speed the Edge voice speaks at.", Help: "1 is normal speed.",
				Default: 0.0, Empty: true, Follows: speechconfig.Speed, Least: config.Num(0.1)},
			{Key: MaxTextLength, Title: "Limit", About: "The most characters one request to Edge takes.", Help: "Longer text is split into several requests.",
				Default: DefaultLimit, Counts: "characters", Least: config.Num(1), Advanced: true},
		}}})
}
