package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	diagnosticsconfig "github.com/nickheyer/icebath/v2/internal/diagnostics/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// What of the diagnostics no backup holds: the memory dumps, which tell of a process at one moment and are large, never anything a
// restore should bring back
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: diagnosticsconfig.Heapdumps, Shared: true, Kind: backup.Never}}
}
