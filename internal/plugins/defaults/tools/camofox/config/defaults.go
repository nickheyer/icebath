package config

import (
	browserconfig "github.com/nickheyer/icebath/v2/internal/browser/config"
	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: browserconfig.Key,
		Title:  "Camofox",
		About:  "Firefox-based browsing through Camofox",
		Order:  40,
		Settings: []config.Setting{
			{Key: URL, Title: "Address", About: "Camofox server URL.",
				Help: "Setting a URL enables the Camofox tools.", Default: "", Empty: true, Env: []string{URLEnv}, Private: true},
			{Key: APIKey, Title: "API key", About: "Your Camofox API key.",
				Help: "Use the server's CAMOFOX_API_KEY. Required for cookie imports.", Default: "", Env: []string{APIKeyEnv},
				Secret: true},
			{Key: ManagedPersistence, Title: "Persistent", About: "Share a Camofox user across sessions to preserve logins and cookies.",
				Default: false},
			{Key: UserID, Title: "User", About: "Camofox user ID shared by this profile's sessions.",
				Help: "Leave empty to use a separate user for each session.", Default: "", Empty: true, Env: []string{UserIDEnv}, Advanced: true},
			{Key: SessionKey, Title: "Tab group", About: "Tab group to use for the selected Camofox user.",
				Help: "Requires User. Leave empty to use a separate group for each task.", Default: "", Empty: true,
				Env: []string{SessionKeyEnv}, Advanced: true},
			{Key: AdoptExistingTab, Title: "Reuse tab", About: "Reuse an existing tab instead of opening a new one.",
				Default: false, Env: []string{AdoptExistingTabEnv}, Advanced: true},
			{Key: RewriteLoopback, Title: "Route localhost", About: "Route localhost URLs through the Docker host when Camofox runs in Docker.",
				Default: false, Env: []string{RewriteLoopbackEnv}, Advanced: true},
			{Key: LoopbackHostAlias, Title: "Docker host", About: "Hostname Camofox uses to reach the Docker host.",
				Default: "host.docker.internal", Env: []string{LoopbackHostAliasEnv}, Advanced: true},
			{Key: CookiesDir, Title: "Cookies", About: "Folder for importing cookies.txt files.", Default: "~/.camofox/cookies",
				Path: &config.Path{Kind: config.PathFolder}, Advanced: true},
		},
	}})
}
