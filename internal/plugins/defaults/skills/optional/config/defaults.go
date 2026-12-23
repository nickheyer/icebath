package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: skillsconfig.Key,
		Into:   skillsconfig.Key,
		Title:  "Optional skills",
		About:  "Additional skills available to install",
		Order:  50,
		Settings: []config.Setting{
			{Key: Path, Title: "Source folder", About: "Source folder for optional skills.",
				Help: "Leave blank to use the built-in copy.", Default: "", Empty: true,
				Env: []string{"ICEBATH_OPTIONAL_SKILLS"}, Path: &config.Path{Kind: config.PathFolder, Exists: true}, Advanced: true},
		},
	}})
}
