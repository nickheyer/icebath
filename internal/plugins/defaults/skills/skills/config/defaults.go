package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/skills"
	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
)

// Sections of what the profile's skills declare: the values they read, and the variables they need
type declared struct {
	registry *skills.Registry
}

func Register(cfg *config.Config, registry *skills.Registry) {
	cfg.Register(declared{registry: registry})
	cfg.Register(config.Sections{{
		Key:    Hub,
		Parent: skillsconfig.Key,
		Title:  "Skills hub",
		About:  "GitHub authentication for the skills hub",
		Order:  30,
		Settings: []config.Setting{
			{Key: GitHubToken, Title: "Token", About: "Your GitHub personal access token for the skills hub.",
				Help: "Raises the GitHub request allowance from 60 to 5,000 per hour. Without a token, uses gh credentials or anonymous access.", Default: "", Env: []string{"GITHUB_TOKEN", "GH_TOKEN"},
				Secret: true},
			{Key: GitHubAppID, Title: "App", About: "GitHub App ID for hub authentication.",
				Help: "Also set the private key file and installation ID.", Default: "", Env: []string{"GITHUB_APP_ID"}, Private: true,
				Advanced: true},
			{Key: GitHubAppKey, Title: "Key", About: "GitHub App private key file.", Help: "A .pem file.",
				Default: "", Env: []string{"GITHUB_APP_PRIVATE_KEY_PATH"}, Private: true, Advanced: true,
				Path: &config.Path{Kind: config.PathFile, Exists: true}},
			{Key: GitHubAppInstallation, Title: "Installation", About: "GitHub App installation ID.",
				Default: "", Env: []string{"GITHUB_APP_INSTALLATION_ID"}, Private: true, Advanced: true},
		},
	}})
}

func (declared) Prefixes() []string {
	return []string{skillsconfig.Values, skillsconfig.Variables}
}

func (d declared) Sections(values *config.Config) []config.Section {
	scope := d.registry.Scope(values, "")
	return []config.Section{
		{
			Key:      skillsconfig.Values,
			Parent:   skillsconfig.Key,
			Title:    "Skill options",
			About:    "Settings declared by installed skills",
			Order:    20,
			Settings: scope.ConfigSettings(),
		},
		{
			Key:      skillsconfig.Variables,
			Parent:   skillsconfig.Key,
			Title:    "Skill secrets",
			About:    "Credentials required by installed skills",
			Order:    10,
			Settings: scope.VariableSettings(),
		},
	}
}
