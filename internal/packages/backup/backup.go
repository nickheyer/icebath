package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// The programs the profile chose; the programs themselves, the pins and Python environments of the store every profile shares and the
// environments of the profile are fetched again on any computer, so no backup holds them
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "programs", Kind: backup.State, Title: "Programs chosen"},
		{Path: "environments", Kind: backup.Never},
		{Path: "tools", Shared: true, Kind: backup.Never},
		{Path: "packages", Shared: true, Kind: backup.Never},
	}
}
