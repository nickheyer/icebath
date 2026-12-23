package projects

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/projects/extensions"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/projects/prompt"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/projects/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/projects/tools"
)

// Register wires up the projects plugin service, slash commands, tools, prompt section, and extension hooks.
func Register(registries *plugins.Registries) {
	host := registries.Projects.Host()
	verbs := server.Register(registries.Server, registries.Config, host, registries.Sessions)
	registerSlash(registries.Slash, verbs)
	tools.Register(registries.Tools, host, registries.Runner, registries.Prompt)
	prompt.Register(registries.Prompt, host)
	extensions.Register(registries.Extensions, host, registries.Sessions)
}
