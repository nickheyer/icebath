package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{Key: Key, Parent: speechconfig.TTS, Title: "KittenTTS", About: "A small voice model that runs on this computer",
		Order: 100, Settings: []config.Setting{
			{Key: Voice, Title: "Voice", About: "The KittenTTS voice that speaks.", Default: DefaultVoice},
			{Key: Model, Title: "Model", About: "The KittenTTS model that speaks.", Default: DefaultModel},
			{Key: Speed, Title: "Speed", About: "The speed the KittenTTS voice speaks at.",
				Help: "1 is normal speed.", Default: 0.0, Empty: true, Follows: speechconfig.Speed, Least: config.Num(0.1)},
			{Key: CleanText, Title: "Tidy", About: "Tidy the text before KittenTTS speaks it.", Default: true},
			{Key: MaxTextLength, Title: "Limit", About: "The most characters one request to KittenTTS takes.",
				Help: "Longer text is split into several requests.", Default: DefaultLimit, Counts: "characters", Least: config.Num(1),
				Advanced: true},
		}}})
}
