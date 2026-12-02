package web

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/web/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/web/cli"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/web/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/web/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/web/tools"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/web/web"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	reader := tools.Register(registries.Tools, registries.Web, registries.Terminal.Host())
	web.Register(registries.Web, reader)
	server.Register(registries.Server, registries.Config, registries.Web)
	app.Register(registries.App, registries.Views)
	cli.Register(registries.CLI)
}
