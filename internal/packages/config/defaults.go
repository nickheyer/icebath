package config

import "github.com/nickheyer/icebath/v2/internal/config"

// Registers the package manager's settings
func Register(cfg *config.Config) {
	cfg.Register(config.Sections{
		{
			Key:   Key,
			Title: "Programs",
			About: "Programs icebath downloads for its features",
			Group: config.GroupApp,
			Order: 50,
			Settings: []config.Setting{
				{Key: LazyInstalls, Title: "Download when needed", About: "Offer to download missing programs after your approval.",
					Default: true, Env: []string{"ICEBATH_LAZY_INSTALLS"}},
			},
		},
		{
			Key:    PathKey,
			Global: true,
			Title:  "On your PATH",
			About:  "Make installed commands available to other programs",
			Into:   Key,
			Settings: []config.Setting{
				{Key: LinkPrograms, Title: "Link commands", About: "Add installed commands to PATH.",
					Help: "Links the commands into the icebath command's folder, so any program finds them. The container image always " +
						"links them.", Default: false},
			},
		},
	})
}
