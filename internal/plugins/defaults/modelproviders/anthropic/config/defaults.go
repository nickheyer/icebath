package config

import "github.com/lotekrelay/icebath/v2/internal/config"

// Register declares where Claude Code keeps its sign-in and settings, which can hold an API key and MCP server secrets in a person's home
// folder, so commands, sandboxes, file tools, chats, exports and backups never get them.
func Register(cfg *config.Config) {
	cfg.Register(config.Credentials{
		Home: []string{".claude/.credentials.json", ".claude.json"},
	})
}
