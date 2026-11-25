package program

import (
	"github.com/nickheyer/icebath/internal/plugins"
	"github.com/nickheyer/icebath/internal/plugins/defaults/extensions/program/runtime"
)

func Register(registries *plugins.Registries) {
	runtime.Register(registries.Extensions, registries.Terminal.Host())
}
