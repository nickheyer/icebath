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
				{Key: LazyInstalls, Title: "Download when needed", About: "Let tools download what they are missing the first time they are used.",
					Help: "Setting ICEBATH_DISABLE_LAZY_INSTALLS=1 turns this off for every profile.", Default: true},
			},
		},
		{
			Key:    PathKey,
			Global: true,
			Title:  "On your PATH",
			About:  "Commands of the programs icebath installed, for any program",
			Into:   Key,
			Settings: []config.Setting{
				{Key: LinkPrograms, Title: "Link commands", About: "Put the commands of the programs icebath installed on your PATH.",
					Help: "Links commands such as python3, node and npm into the folder the icebath command is in, so any program finds them. " +
						"The container image always links them.", Default: false},
			},
		},
	})
}
