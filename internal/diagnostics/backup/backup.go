package backup

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	diagnosticsconfig "github.com/lotekrelay/icebath/v2/internal/diagnostics/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps excludes diagnostics memory dumps from backups because they are large point-in-time snapshots.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: diagnosticsconfig.Heapdumps, Shared: true, Kind: backup.Never}}
}
