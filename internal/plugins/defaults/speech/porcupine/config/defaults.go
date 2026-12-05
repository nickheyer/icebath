package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
)

// Register registers Porcupine's settings. keywords lists the installed Porcupine's built-in keywords.
func Register(cfg *config.Config, keywords func(values *config.Config) []config.Option) {
	cfg.Register(config.Sections{{Key: Key, Parent: speechconfig.Wake, Title: "Porcupine", About: "Wake-word detection with a free Picovoice key",
		Order: 30, Settings: []config.Setting{
			{Key: Keyword, Title: "Keyword", About: "Wake word for Porcupine.",
				Help: "Use a built-in keyword or a path to a .ppn keyword file. Leave empty to use the first built-in keyword.", Default: "",
				Empty: true, NamesOf: keywords},
		}}})
}
