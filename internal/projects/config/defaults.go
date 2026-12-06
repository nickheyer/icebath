package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
)

func Register(cfg *config.Config, names func() []config.Option) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Projects",
		About: "Named workspaces for sessions",
		Into:  sessionsconfig.Key,
		Settings: []config.Setting{
			{Key: Active, Title: "Default project", About: "Default workspace for sessions without an explicit folder.",
				Help:    "Also selectable in /projects.",
				Default: "", Empty: true, Names: names, Picks: PickProject, Apply: config.NewSessions},
		},
	}})
}
