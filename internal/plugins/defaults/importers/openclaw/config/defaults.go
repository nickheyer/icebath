package config

import "github.com/lotekrelay/icebath/v2/internal/config"

// Register declares where OpenClaw keeps its keys, bot tokens and channel credentials, under its current and earlier folder names in a
// person's home folder, so commands, sandboxes, file tools, chats, exports and backups never get them.
func Register(cfg *config.Config) {
	cfg.Register(config.Credentials{
		Home: []string{".openclaw/credentials", ".openclaw/openclaw.json", ".clawdbot/credentials", ".clawdbot/clawdbot.json",
			".moltbot/credentials", ".moltbot/moltbot.json"},
	})
}
