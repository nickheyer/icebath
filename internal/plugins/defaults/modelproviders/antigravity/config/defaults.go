package config

import "github.com/nickheyer/icebath/v2/internal/config"

// Register declares where the Antigravity command-line tool and IDE keep their sign-ins in a person's home folder, so commands, sandboxes,
// file tools, chats, exports and backups never get them, and what the client secret and tokens of a Google sign-in look like, so one is
// masked wherever it shows up.
func Register(cfg *config.Config) {
	cfg.Register(config.Credentials{
		Home: []string{".gemini/antigravity-cli", ".gemini/antigravity", ".config/Antigravity/User/globalStorage",
			".config/Antigravity IDE/User/globalStorage", "Library/Application Support/Antigravity/User/globalStorage",
			"Library/Application Support/Antigravity IDE/User/globalStorage", "AppData/Roaming/Antigravity/User/globalStorage",
			"AppData/Roaming/Antigravity IDE/User/globalStorage"},
		Shapes: []config.CredentialShape{
			{Pattern: `GOCSPX-[A-Za-z0-9_-]{8,}`, Glued: true}, {Pattern: `ya29\.(?:[a-z]\.)?[A-Za-z0-9_-]{20,}`, Glued: true},
			{Pattern: `1//0[A-Za-z0-9_-]{20,}`, Glued: true},
		},
	})
}
