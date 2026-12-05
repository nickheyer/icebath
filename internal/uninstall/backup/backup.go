package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps excludes the uninstall record from every backup, because it describes this computer's current state.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "uninstall.json", Shared: true, Kind: backup.Never}}
}
