package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// What every profile's folder and the folder they share hold beside what the features keep: the profile's name and description, its logs,
// its caches and locks, which no backup holds, the records of the windows working on profiles, and the archives of profiles exported
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "profile.yaml", Kind: backup.State},
		{Path: "logs", Title: "Logs"},
		{Path: "cache", Kind: backup.Never},
		{Path: "scratch", Kind: backup.Never},
		{Path: "locks", Kind: backup.Never},
		{Path: "logs", Shared: true, Title: "Logs"},
		{Path: "cache", Shared: true, Kind: backup.Never},
		{Path: "windows", Shared: true, Kind: backup.Never},
		{Path: "profile-exports", Shared: true, Title: "Profile exports"},
	}
}
