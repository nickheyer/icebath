package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// What hooks printed past the size a reply takes, of the moment
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "hook_outputs", Kind: backup.Never}}
}
