package web

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/web/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/web/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/web/slash"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/web/tools"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/web/web"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	reader := tools.Register(registries.Tools, registries.Web, registries.Terminal.Host())
	web.Register(registries.Web, reader)
	server.Register(registries.Server, registries.Config, registries.Web)
	slash.Register(registries.Slash, registries.Web)
}
