package checkpoints

import (
	checkpointsconfig "github.com/nickheyer/icebath/v2/internal/checkpoints/config"
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/checkpoints/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/checkpoints/cli"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/checkpoints/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/checkpoints/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/checkpoints/tools"
)

func Register(registries *plugins.Registries) {
	host := registries.Terminal.Host()
	checkpointsconfig.Register(registries.Config)
	forget := tools.Register(registries.Tools, host)
	registerSessions(registries.Sessions, registries.Config, forget)
	slash.Register(registries.Slash, registries.Sessions, host)
	server.Register(registries.Server, registries.Config, registries.Sessions, host)
	cli.Register(registries.CLI)
	app.Register(registries.App)
	registerLaunch(registries.Launch)
	registerProfile(registries.Profile, registries.Config)
	registerStatus(registries.Status)
}
