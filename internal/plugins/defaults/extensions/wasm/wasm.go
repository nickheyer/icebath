package wasm

import (
	"github.com/nickheyer/icebath/internal/plugins"
	"github.com/nickheyer/icebath/internal/plugins/defaults/extensions/wasm/runtime"
)

func Register(registries *plugins.Registries) {
	runtime.Register(registries.Extensions)
}
