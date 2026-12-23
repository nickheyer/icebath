package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{Key: Key, Parent: speechconfig.STT, Title: "whisper.cpp", About: "Models for the bundled whisper.cpp engine",
		Order: 15, Settings: []config.Setting{
			{Key: Model, Title: "Model", About: "Model file for whisper.cpp.",
				Help: "A file from whisper.cpp's model repository, downloaded on first use, or a model file's path. Your own command gets the " +
					"value as {model}. Leave empty to use the first listed file that fits the language.", Default: "", Empty: true},
			{Key: Language, Title: "Language", About: "Spoken language for transcription.",
				Help: "Your own command gets the value as {language}.", Default: "", Empty: true, Follows: speechconfig.Language},
			{Key: VAD, Title: "Voice detection model", About: "Voice detection model file for whisper.cpp.",
				Help: "A file from whisper.cpp's voice detection model repository, or a model file's path. Leave empty to use the first " +
					"listed file.", Default: "", Empty: true, Advanced: true},
		}}})
}
