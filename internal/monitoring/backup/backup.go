package backup

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps excludes the local monitoring HMAC key from backups so restored installs generate distinct exported IDs.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "monitoring", Shared: true, Kind: backup.Never}}
}
