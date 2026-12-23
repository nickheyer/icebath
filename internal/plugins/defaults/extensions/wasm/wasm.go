package wasm

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/wasm/runtime"
)

func Register(registries *plugins.Registries) {
	runtime.Register(registries.Extensions)
}
