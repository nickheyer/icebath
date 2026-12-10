package config

import "github.com/nickheyer/icebath/v2/internal/config"

// Register adds package manager settings.
func Register(cfg *config.Config) {
	cfg.Register(config.Sections{
		{
			Key:   Key,
			Title: "Programs",
			About: "Downloads and PATH links",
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
					Help: "Links commands into the icebath bin folder so other programs can find them. Container images always enable this.", Default: false},
			},
		},
	})
}
