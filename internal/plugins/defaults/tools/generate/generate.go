package generate

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/generate/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/generate/slash"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/generate/tools"
	coretools "github.com/lotekrelay/icebath/v2/internal/tools"
)

func Register(registries *plugins.Registries) {
	services := registries.Generation.Host()
	journal := &coretools.Journal{Name: "image_tools"}
	tools.Register(registries.Tools, services, registries.Terminal.Host(), journal)
	verbs := server.Register(registries.Server, registries.Config, services, registries.Provider, journal, registries.Sessions,
		registries.Terminal.Host(), registries.Tools)
	slash.Register(registries.Slash, services, verbs)
}
