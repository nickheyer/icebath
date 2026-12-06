// The skill curator: it tends the skills the agent wrote, marking idle ones stale, archiving those nobody used and, when the profile lets
// a model, merging those that overlap. Every run is kept with what it did and can be put back
package curator

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/curator/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/curator/cli"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/curator/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/curator/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/curator/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/curator/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/curator/status"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	registerAuxiliary(registries.Auxiliary)
	curator := server.Register(registries.Server, registries.Config, registries.Skills, registries.Runner, registries.Sessions,
		registries.Tools, registries.Provider)
	registerRunner(registries.Runner, curator)
	registerProfile(registries.Profile, curator)
	status.Register(registries.Status, curator)
	doctor.Register(registries.Doctor, registries.Skills)
	slash.Register(registries.Slash, curator)
	cli.Register(registries.CLI)
	app.Register(registries.App)
	registerBackup(registries.Backup)
	registerPause(registries.Pause)
}
