package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
)

// Register registers Sherpa's settings. models lists the keyword models that the Model setting can pick.
func Register(cfg *config.Config, models func(values *config.Config) []config.Option) {
	cfg.Register(config.Sections{{Key: Key, Parent: speechconfig.Wake, Title: "Sherpa", About: "Local detection of custom wake phrases",
		Order: 10, Settings: []config.Setting{
			{Key: Model, Title: "Model", About: "Keyword model archive from the speech engine's model release.",
				Help: "Leave empty to use the first listed model that can spell the wake phrase.", Default: "", Empty: true, NamesOf: models,
				Advanced: true},
			// Read by the listener on the computer the app runs on, which looks for it there as it is set, so the settings look for nothing
			{Key: ModelDir, Title: "Folder", About: "Folder containing a Sherpa keyword model.", Help: "Overrides Model when set.",
				Default: "", Empty: true,
				Path: &config.Path{Kind: config.PathFolder}, Advanced: true},
		}}})
}
