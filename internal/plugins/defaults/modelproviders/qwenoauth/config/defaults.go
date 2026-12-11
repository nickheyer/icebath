package config

import "github.com/nickheyer/icebath/v2/internal/config"

// Register declares where the Qwen command-line tool keeps its sign-in in a person's home folder, so commands, sandboxes, file tools,
// chats, exports and backups never get them.
func Register(cfg *config.Config) {
	cfg.Register(config.Credentials{
		Home: []string{".qwen/oauth_creds.json"},
	})
}
