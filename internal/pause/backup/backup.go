package backup

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Include global and per-profile pause files in backups so active stops persist across restores.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "paused.json", Shared: true, Kind: backup.State, Title: "Emergency stop"},
		{Path: "paused.json", Kind: backup.State, Title: "Emergency stop"},
	}
}
