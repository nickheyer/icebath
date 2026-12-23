package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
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
			{Key: Scan, Title: "Find repositories", About: "Show git repositories found on disk as projects, even without sessions.",
				Help: "Repositories are found in the scan folders, or by apps that scan their own disk.", Default: true},
			{Key: Roots, Title: "Scan folders", About: "Folders searched for git repositories.",
				Help: "Paths that are not absolute start at your home folder.", Default: []string{}, Empty: true,
				Entry: &config.Entry{Noun: "folder"}},
			{Key: Skipped, Title: "Skipped folders", About: "Folders never searched for git repositories.",
				Help: "Everything inside a skipped folder is left out too.", Default: []string{}, Empty: true,
				Entry: &config.Entry{Noun: "folder"}, Advanced: true},
		},
	}})
}
