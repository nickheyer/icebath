package backup

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps returns per-profile and shared profile metadata, log, cache, lock, export and upload entries for backup. Archives clients
// uploaded for an import or an install live an hour at most, so no backup keeps them.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: profile.UploadsFolder, Shared: true, Kind: backup.Never},
		{Path: "profile.yaml", Kind: backup.State},
		{Path: "logs", Title: "Logs"},
		{Path: "cache", Kind: backup.Never},
		{Path: "scratch", Kind: backup.Never},
		{Path: "locks", Kind: backup.Never},
		{Path: "logs", Shared: true, Title: "Logs"},
		{Path: "cache", Shared: true, Kind: backup.Never},
		{Path: "acts.json", Shared: true, Kind: backup.Never},
		{Path: "acts.lock", Shared: true, Kind: backup.Never},
		{Path: "location", Shared: true, Kind: backup.Never},
		{Path: "profile-exports", Shared: true, Title: "Profile exports"},
	}
}
