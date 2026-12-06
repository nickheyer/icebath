package spotify

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/account"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/status"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/tools"
)

// Spotify: the seven tools the agent plays, finds and keeps music with on the Spotify account of a profile, offered once it is signed in;
// the sign-in in a browser with the user's own app, kept in the profile's folder and renewed; /spotify and the Spotify screen to sign in
// and control what plays from a session or a terminal
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	accounts := account.New(registries.Config)
	tools.Register(registries.Tools, accounts)
	verbs := server.Register(registries.Server, registries.Config, accounts)
	registerSlash(registries.Slash, verbs)
	app.Register(registries.App, registries.Views)
	registerProfile(registries.Profile, accounts)
	doctor.Register(registries.Doctor, accounts)
	status.Register(registries.Status, accounts)
	security.Register(registries.Security, accounts)
	registerBackup(registries.Backup)
	registerUninstall(registries.Uninstall, accounts)
	monitoring.Register(registries.Monitoring, registries.Config, accounts)
}
