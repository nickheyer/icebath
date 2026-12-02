package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// The record of what the last uninstall left behind, which says what is on this computer now and so is never in a backup
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "uninstall.json", Shared: true, Kind: backup.Never}}
}
