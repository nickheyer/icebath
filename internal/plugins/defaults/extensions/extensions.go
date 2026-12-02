package extensions

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/program"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/wasm"
)

func Register(registries *plugins.Registries) {
	program.Register(registries)
	wasm.Register(registries)
	installed.Register(registries)
}
