// Skill curator marks stale skills, archives unused skills, and merges overlapping skills with an undo log.
package curator

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/curator/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/curator/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/curator/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/curator/slash"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/curator/status"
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
	registerBackup(registries.Backup)
	registerPause(registries.Pause, curator)
}
