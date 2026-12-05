package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
)

// Register registers openWakeWord's settings. bundled lists the wake models that the installed openWakeWord bundles.
func Register(cfg *config.Config, bundled func(values *config.Config) []config.Option) {
	cfg.Register(config.Sections{{Key: Key, Parent: speechconfig.Wake, Title: "openWakeWord", About: "Wake-phrase detection with a trained model",
		Order: 20, Settings: []config.Setting{
			// Read by the listener on the computer the app runs on, which looks for it there as it is set, so the settings look for nothing
			{Key: Model, Title: "Model", About: "Trained model file for your wake phrase.",
				Help:    "A bundled openWakeWord model, or your own model file. Setting a model makes Automatic select openWakeWord.",
				Default: "", Path: &config.Path{Kind: config.PathFile}, NamesOf: bundled, Advanced: true},
		}}})
}
