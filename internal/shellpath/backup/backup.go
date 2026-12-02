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

// The record of what the first start after an install finished, which says what this computer's install did and so is never in a backup:
// a restore elsewhere would leave what the install there owes undone
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: install.SettledName, Shared: true, Kind: backup.Never}}
}
