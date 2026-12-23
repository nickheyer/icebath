package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
)

// Register adds Porcupine settings. keywords returns options for built-in wake keywords.
func Register(cfg *config.Config, keywords func(values *config.Config) []config.Option) {
	cfg.Register(config.Sections{{Key: Key, Parent: speechconfig.Wake, Title: "Porcupine", About: "Wake-word detection with a free Picovoice key",
		Order: 30, Settings: []config.Setting{
			{Key: Keyword, Title: "Keyword", About: "Wake word for Porcupine.",
				Help: "Use a built-in keyword or a path to a .ppn keyword file. Leave empty to use the first built-in keyword.", Default: "",
				Empty: true, NamesOf: keywords},
		}}})
}
