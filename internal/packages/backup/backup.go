package backup

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

// Register adds the profile's chosen programs to what host backs up.
func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keep only the profile's selected program list. Downloaded tools and environments are reinstalled on restore.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "programs", Kind: backup.State, Title: "Programs chosen"},
		{Path: "environments", Kind: backup.Never},
		{Path: "tools", Shared: true, Kind: backup.Never},
		{Path: "packages", Shared: true, Kind: backup.Never},
	}
}
