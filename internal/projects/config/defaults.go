package config

import "github.com/nickheyer/icebath/v2/internal/config"

func Register(cfg *config.Config, names func() []config.Option) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Projects",
		About: "Named groups of folders sessions work in",
		Group: config.GroupSessions,
		Order: 15,
		Settings: []config.Setting{
			{Key: Active, Title: "Start project", About: "The project whose main folder new sessions start in when they name no folder.",
				Help:    "Chat apps, jobs, the API and icebath opened in your home folder start there. Work in it on /projects sets it too.",
				Default: "", Empty: true, Names: names, Picks: PickProject, Apply: config.NewSessions},
		},
	}})
}
