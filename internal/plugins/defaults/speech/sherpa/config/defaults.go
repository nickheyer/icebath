package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
)

// Register adds Sherpa settings. models returns options for available keyword spotting models.
func Register(cfg *config.Config, models func(values *config.Config) []config.Option) {
	cfg.Register(config.Sections{{Key: Key, Parent: speechconfig.Wake, Title: "Sherpa", About: "Local detection of custom wake phrases",
		Order: 10, Settings: []config.Setting{
			{Key: Model, Title: "Model", About: "Keyword model archive from the speech engine's model release.",
				Help: "Leave empty to use the first listed model that can spell the wake phrase.", Default: "", Empty: true, NamesOf: models,
				Advanced: true},
			// Resolved locally by the wake listener at runtime without host-side path validation.
			{Key: ModelDir, Title: "Folder", About: "Folder containing a Sherpa keyword model.", Help: "Overrides Model when set.",
				Default: "", Empty: true,
				Path: &config.Path{Kind: config.PathFolder}, Advanced: true},
		}}})
}
