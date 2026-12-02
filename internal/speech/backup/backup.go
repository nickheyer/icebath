package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// What voice mode holds while it runs, such as the lock of the one icebath that listens for the wake word, which no backup holds
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "runtime", Shared: true, Kind: backup.Never}}
}
