package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
)

// Register adds openWakeWord settings. bundled returns options for models included with the installed package.
func Register(cfg *config.Config, bundled func(values *config.Config) []config.Option) {
	cfg.Register(config.Sections{{Key: Key, Parent: speechconfig.Wake, Title: "openWakeWord", About: "Wake-phrase detection with a trained model",
		Order: 20, Settings: []config.Setting{
			// Resolved locally by the wake listener at runtime without host-side path validation.
			{Key: Model, Title: "Model", About: "Trained model file for your wake phrase.",
				Help:    "A bundled openWakeWord model, or your own model file. Setting a model makes Automatic select openWakeWord.",
				Default: "", Path: &config.Path{Kind: config.PathFile}, NamesOf: bundled, Advanced: true},
		}}})
}
