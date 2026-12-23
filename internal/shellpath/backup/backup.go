package backup

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
)

type kept struct{}

// Register adds settled.json to host as a file no backup takes.
func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps leaves settled.json out of every backup. It records which tasks after an install finished on this computer, so a restore on
// another computer runs that computer's own tasks after its install.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: install.SettledName, Shared: true, Kind: backup.Never}}
}
