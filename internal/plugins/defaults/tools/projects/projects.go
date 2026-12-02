package projects

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/projects/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/projects/extensions"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/projects/prompt"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/projects/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/projects/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/projects/tools"
)

// Named groups of folders sessions work in: the projects tool, the section of the prompt naming the project a session works in, /projects,
// the Projects screen and the service behind it
func Register(registries *plugins.Registries) {
	host := registries.Projects.Host()
	verbs := server.Register(registries.Server, registries.Config, host, registries.Sessions)
	slash.Register(registries.Slash, verbs)
	tools.Register(registries.Tools, host, registries.Runner)
	prompt.Register(registries.Prompt, host)
	app.Register(registries.App)
	extensions.Register(registries.Extensions, host, registries.Sessions)
}
