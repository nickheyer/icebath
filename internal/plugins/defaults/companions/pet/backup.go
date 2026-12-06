package pet

import (
	"path"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/store"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// Keeps lists the pet files that every profile shares. The user's own pets, hatched or added from their files, are backed up, because no
// download restores them. The downloaded pets are left out, because their sources are recorded and a restore downloads them again. The
// running hatches are backed up, because their pictures cost money to draw again. The record of how the windows drew the pet is left out,
// because only this computer's windows write it.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: path.Join(store.Folder, store.Mine), Shared: true, Kind: backup.Data, Title: "Pets"},
		{Path: path.Join(store.Folder, store.Downloaded), Shared: true, Kind: backup.Never},
		{Path: path.Join(store.Folder, store.Record), Shared: true, Kind: backup.State},
		{Path: path.Join(store.Folder, store.Hatching), Shared: true, Kind: backup.Data, Title: "Pets being hatched"},
		{Path: path.Join(store.Folder, store.DrawnRecord), Shared: true, Kind: backup.Never},
	}
}
