package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{Key: Key, Parent: speechconfig.TTS, Title: "KittenTTS", About: "Compact speech model running locally",
		Order: 100, Settings: []config.Setting{
			{Key: Voice, Title: "Voice", About: "KittenTTS voice to use.", Help: "Leave empty to use the model's first voice.", Default: "",
				Empty: true},
			{Key: Model, Title: "Model", About: "KittenTTS speech model.",
				Help: "A Hugging Face repository with a KittenTTS model. Leave empty to use the first listed model.", Default: "", Empty: true},
			{Key: Speed, Title: "Speed", About: "Speech speed multiplier.",
				Help: "1 is normal speed.", Default: 0.0, Empty: true, Follows: speechconfig.Speed, Least: config.Num(0.1)},
			{Key: CleanText, Title: "Normalize text", About: "Normalize text before speech generation.", Default: true},
			{Key: MaxTextLength, Title: "Text limit", About: "Maximum characters per KittenTTS request.",
				Help: "Longer text is split into several requests.", Default: DefaultLimit, Counts: "characters", Least: config.Num(1),
				Advanced: true},
		}}})
}
