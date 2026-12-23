package extensions

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/program"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/wasm"
)

func Register(registries *plugins.Registries) {
	program.Register(registries)
	wasm.Register(registries)
	installed.Register(registries)
}
