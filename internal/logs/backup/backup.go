package backup

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Process records are excluded from backups because restoring them would report stale unexpected exits. Logs are backed up per profile.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "processes", Shared: true, Kind: backup.Never}}
}
