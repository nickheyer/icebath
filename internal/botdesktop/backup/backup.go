package backup

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps excludes the desktop state directory (which contains browser cookies and passwords) and the host package record from backups.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "bot-desktop", Kind: backup.Never}, {Path: "bot-desktop-packages.txt", Shared: true, Kind: backup.Never}}
}
