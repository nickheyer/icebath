package diskcleanup

import (
	"path"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// Keeps declares the disk cleanup tracking record and audit log files for profile backups.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: path.Join(cleanup.Folder, cleanup.File), Title: "Disk cleanup record"},
		{Path: path.Join(cleanup.Folder, cleanup.LogFile), Title: "Disk cleanup log"},
		{Path: path.Join(cleanup.Folder, cleanup.File) + ".bak", Kind: backup.Never},
	}
}
