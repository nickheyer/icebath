// Camofox as a browser plugin: the camofox browser tools on a self hosted camofox-browser server, its tab a page browser_vault fills, and
// `icebath camofox`
package camofox

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/camofox/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/camofox/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/camofox/backup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/camofox/cli"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/camofox/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/camofox/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/camofox/tools"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	auxiliary.Register(registries.Auxiliary)
	c := tools.Register(registries.Tools, registries.Sessions, registries.Browser, registries.Config)
	server.Register(registries.Server, registries.Config, c)
	app.Register(registries.Views)
	cli.Register(registries.CLI)
	backup.Register(registries.Backup)
}
