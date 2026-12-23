package checkpoints

import (
	checkpointsconfig "github.com/lotekrelay/icebath/v2/internal/checkpoints/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/checkpoints/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/checkpoints/slash"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/checkpoints/tools"
)

func Register(registries *plugins.Registries) {
	host := registries.Terminal.Host()
	checkpointsconfig.Register(registries.Config)
	forget := tools.Register(registries.Tools, host)
	registerSessions(registries.Sessions, registries.Config, forget)
	verbs := server.Register(registries.Server, registries.Config, registries.Sessions, host)
	slash.Register(registries.Slash, registries.Sessions, host, verbs, report{})
	registerProfile(registries.Profile, registries.Config)
	registerStatus(registries.Status)
}
