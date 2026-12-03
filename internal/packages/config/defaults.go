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
				{Key: LazyInstalls, Title: "Download when needed", About: "Let a tool offer to download a program it lacks, which you agree to first.",
					Default: true, Env: []string{"ICEBATH_LAZY_INSTALLS"}},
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
					Help: "Links the commands into the icebath command's folder, so any program finds them. The container image always " +
						"links them.", Default: false},
			},
		},
	})
}
