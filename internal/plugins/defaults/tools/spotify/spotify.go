package spotify

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/spotify/account"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/spotify/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/spotify/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/spotify/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/spotify/security"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/spotify/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/spotify/status"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/spotify/tools"
)

// Registers Spotify config, tools, RPC service, /spotify slash command, and health/security checks
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	accounts := account.New(registries.Config)
	tools.Register(registries.Tools, accounts)
	verbs := server.Register(registries.Server, registries.Config, accounts)
	registerSlash(registries.Slash, verbs)
	registerProfile(registries.Profile, accounts)
	doctor.Register(registries.Doctor, accounts)
	status.Register(registries.Status, accounts)
	security.Register(registries.Security, accounts)
	registerBackup(registries.Backup)
	registerUninstall(registries.Uninstall, accounts)
	monitoring.Register(registries.Monitoring, registries.Config, accounts)
}
