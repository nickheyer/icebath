package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: skillsconfig.Key,
		Into:   skillsconfig.Key,
		Title:  "Bundled skills",
		About:  "Skills included with icebath",
		Order:  40,
		Settings: []config.Setting{
			{Key: Path, Title: "Source folder", About: "Custom folder for bundled skills.",
				Help: "Leave blank to use the built-in copy.", Default: "", Empty: true,
				Env: []string{"ICEBATH_BUNDLED_SKILLS"}, Path: &config.Path{Kind: config.PathFolder, Exists: true}, Advanced: true},
		},
	}})
}
