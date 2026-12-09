package spotify

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/account"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/status"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/tools"
)

// Registers Spotify: seven tools that play, find and keep music on a profile's Spotify account, offered after the profile signs in. The
// sign-in runs in a browser with the user's own app, and its tokens are kept in the profile's folder and renewed. /spotify signs in and
// controls playback from a session or a terminal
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
