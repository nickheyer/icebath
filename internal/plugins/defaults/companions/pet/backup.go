package pet

import (
	"path"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/store"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// Keeps lists the shared pet files for backup: user-created pets and active hatches are backed up, while downloaded pets are excluded
// and downloaded again on restore from the record of where they came from.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: path.Join(store.Folder, store.Mine), Shared: true, Kind: backup.Data, Title: "Pets"},
		{Path: path.Join(store.Folder, store.Downloaded), Shared: true, Kind: backup.Never},
		{Path: path.Join(store.Folder, store.Record), Shared: true, Kind: backup.State},
		{Path: path.Join(store.Folder, store.Hatching), Shared: true, Kind: backup.Data, Title: "Pets being hatched"},
	}
}
