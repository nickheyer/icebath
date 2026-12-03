package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// The records of the processes working on the settings folder are never in a backup: a restore that brought one back would tell of a
// process that ended without stopping. The logs themselves are kept with the profiles
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "processes", Shared: true, Kind: backup.Never}}
}
