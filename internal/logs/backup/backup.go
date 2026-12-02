package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// What of the logs no backup holds: the stamps of the processes running now, which only the processes of this computer read and a restore
// must never bring back, as each would tell of a process that ended without stopping. The logs themselves are kept with the profiles
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "logs/running", Shared: true, Kind: backup.Never}}
}
