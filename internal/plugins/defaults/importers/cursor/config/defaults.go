package config

import "github.com/lotekrelay/icebath/v2/internal/config"

// Register declares where Cursor keeps its sign-in and the MCP servers it runs with their secrets in a person's home folder, so commands,
// sandboxes, file tools, chats, exports and backups never get them.
func Register(cfg *config.Config) {
	cfg.Register(config.Credentials{
		Home: []string{".cursor/mcp.json", ".config/Cursor/User/globalStorage", "Library/Application Support/Cursor/User/globalStorage",
			"AppData/Roaming/Cursor/User/globalStorage"},
	})
}
