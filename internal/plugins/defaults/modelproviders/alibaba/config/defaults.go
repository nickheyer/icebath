package config

import "github.com/lotekrelay/icebath/v2/internal/config"

// Register declares where Qwen CLI keeps credentials in the home folder so tools and backups never expose them.
func Register(cfg *config.Config) {
	cfg.Register(config.Credentials{
		Home: []string{".qwen/oauth_creds.json"},
	})
}
