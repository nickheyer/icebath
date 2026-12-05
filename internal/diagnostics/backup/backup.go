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

// Keeps excludes the diagnostics memory dumps from every backup: each dump captures a process at one moment, is large, and is never worth
// restoring
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: diagnosticsconfig.Heapdumps, Shared: true, Kind: backup.Never}}
}
