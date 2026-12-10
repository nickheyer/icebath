package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps returns runtime speech files, such as the wake word listener lock, that are excluded from backups.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "runtime", Shared: true, Kind: backup.Never}}
}
