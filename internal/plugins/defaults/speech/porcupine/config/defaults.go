package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{Key: Key, Parent: speechconfig.Wake, Title: "Porcupine", About: "Wake-word detection with a free Picovoice key",
		Order: 30, Settings: []config.Setting{
			{Key: Keyword, Title: "Keyword", About: "Wake word for Porcupine.",
				Help: "Use a built-in keyword or a path to a .ppn keyword file.", Default: DefaultKeyword},
		}}})
}
