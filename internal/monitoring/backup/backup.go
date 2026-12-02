package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// What of monitoring no backup holds: the key the ids sent to the collector are made with, so a restore on another computer makes ids of
// its own rather than taking this install's
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "monitoring", Shared: true, Kind: backup.Never}}
}
