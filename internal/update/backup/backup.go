package backup

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps includes update receipts, logs, and pending post-update tasks in backups.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "updates", Shared: true, Title: "Update history"},
		{Path: "updates/owed", Shared: true, Kind: backup.State},
	}
}
