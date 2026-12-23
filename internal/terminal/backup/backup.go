package backup

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps returns the profile command home and binaries to back up, excluding transient jobs and sandbox directories.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "home", Title: "Command home folder"},
		{Path: "bin", Title: "Profile programs"},
		{Path: "terminal", Title: "Session working folders"},
		{Path: "jobs", Kind: backup.Never},
		{Path: "sandboxes", Kind: backup.Never},
		{Path: "sandboxes", Shared: true, Kind: backup.Never},
	}
}
