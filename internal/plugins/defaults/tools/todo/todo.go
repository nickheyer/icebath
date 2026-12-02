package todo

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/todo/acp"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/todo/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/todo/tools"
)

func Register(registries *plugins.Registries) {
	tools.Register(registries.Tools, registries.Config, registries.Sessions)
	app.Register(registries.Views)
	acp.Register(registries.ACP)
}
