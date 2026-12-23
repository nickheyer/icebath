package device

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/device/bridge"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/device/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/device/prompt"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/device/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/device/terminal"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/device/tools"
)

func Register(registries *plugins.Registries) {
	b := bridge.New(registries.Terminal.Host())
	terminal.Register(registries.Terminal, b)
	server.Register(registries.Server, registries.Windows, b)
	tools.Register(registries.Tools, b)
	prompt.Register(registries.Prompt, b, registries.Tools)
	hooks.Register(registries.Hooks, b)
}
