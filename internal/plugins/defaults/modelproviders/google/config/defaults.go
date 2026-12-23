package config

import "github.com/lotekrelay/icebath/v2/internal/config"

// Register declares where Google and Antigravity tools store sign-ins in a home folder, plus the shapes of Google API keys and OAuth
// credentials so sandboxes, exports, and logs mask them automatically.
func Register(cfg *config.Config) {
	cfg.Register(config.Credentials{
		Home: []string{
			".gemini/oauth_creds.json",
			".gemini/antigravity-cli",
			".gemini/antigravity",
			".config/Antigravity/User/globalStorage",
			".config/Antigravity IDE/User/globalStorage",
			"Library/Application Support/Antigravity/User/globalStorage",
			"Library/Application Support/Antigravity IDE/User/globalStorage",
			"AppData/Roaming/Antigravity/User/globalStorage",
			"AppData/Roaming/Antigravity IDE/User/globalStorage",
		},
		Shapes: []config.CredentialShape{
			{Pattern: `AIza[A-Za-z0-9_-]{30,}`},
			{Pattern: `AQ\.[A-Za-z0-9_-]{40,}`},
			{Pattern: `GOCSPX-[A-Za-z0-9_-]{8,}`, Glued: true},
			{Pattern: `ya29\.(?:[a-z]\.)?[A-Za-z0-9_-]{20,}`, Glued: true},
			{Pattern: `1//0[A-Za-z0-9_-]{20,}`, Glued: true},
		},
	})
}
