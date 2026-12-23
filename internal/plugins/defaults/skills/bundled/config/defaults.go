package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
)

func Register(cfg *config.Config) {
	// The bundled Google Workspace skill's scripts keep its refresh token, OAuth client secret and pending sign-in at the profile root.
	// What those look like is declared with them, so one is masked wherever it shows up.
	cfg.Register(config.Credentials{Files: []config.CredentialFile{{Path: "google_token.json", Mountable: true},
		{Path: "google_client_secret.json", Mountable: true}, {Path: "google_oauth_pending.json"}},
		Shapes: []config.CredentialShape{
			{Pattern: `GOCSPX-[A-Za-z0-9_-]{8,}`, Glued: true}, {Pattern: `ya29\.(?:[a-z]\.)?[A-Za-z0-9_-]{20,}`, Glued: true},
			{Pattern: `1//0[A-Za-z0-9_-]{20,}`, Glued: true},
		}})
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
