package program

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/program/runtime"
)

func Register(registries *plugins.Registries) {
	runtime.Register(registries.Extensions, registries.Terminal.Host())
}
