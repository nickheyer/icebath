package todo

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/todo/tools"
)

func Register(registries *plugins.Registries) {
	tools.Register(registries.Tools, registries.Config, registries.Sessions)
	registerAcp(registries.ACP)
}
