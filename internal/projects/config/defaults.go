package config

import "github.com/nickheyer/icebath/v2/internal/config"

func Register(cfg *config.Config, names func() []config.Option) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Projects",
		About: "Named workspaces for sessions",
		Group: config.GroupSessions,
		Order: 15,
		Settings: []config.Setting{
			{Key: Active, Title: "Default project", About: "Project for new sessions without an explicit working folder.",
				Help:    "Applies to chats, jobs, API requests, and icebath launched from your home folder. You can also select the default in /projects.",
				Default: "", Empty: true, Names: names, Picks: PickProject, Apply: config.NewSessions},
		},
	}})
}
