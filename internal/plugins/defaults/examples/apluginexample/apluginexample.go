package apluginexample

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/examples/apluginexample/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/examples/apluginexample/cli"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/examples/apluginexample/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/examples/apluginexample/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/examples/apluginexample/status"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	server.Register(registries.Server, registries.Config)
	app.Register(registries.App)
	cli.Register(registries.CLI)
	status.Register(registries.Status)
}
