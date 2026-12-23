package backup

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps excludes the uninstall record from backups because it reflects local machine state.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "uninstall.json", Shared: true, Kind: backup.Never}}
}
