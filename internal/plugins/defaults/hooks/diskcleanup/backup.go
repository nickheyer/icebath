package diskcleanup

import (
	"path"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// The record of what disk cleanup tracks for the profile and its audit log. The copy of the record kept before each change is made again
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: path.Join(cleanup.Folder, cleanup.File), Title: "Disk cleanup record"},
		{Path: path.Join(cleanup.Folder, cleanup.LogFile), Title: "Disk cleanup log"},
		{Path: path.Join(cleanup.Folder, cleanup.File) + ".bak", Kind: backup.Never},
	}
}
