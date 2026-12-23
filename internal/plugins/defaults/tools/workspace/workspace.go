package workspace

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/workspace/server"
)

// Register registers the workspace file service, which browses and edits a session's files wherever its terminal runs.
func Register(registries *plugins.Registries) {
	server.Register(registries.Server, registries.Config, registries.Sessions, registries.Terminal.Host(), registries.Tools)
}
