package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/install"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps excludes the per-machine first-start install record from backups so restores elsewhere run local post-install steps.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: install.SettledName, Shared: true, Kind: backup.Never}}
}
