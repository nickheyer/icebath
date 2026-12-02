package backup

import (
	"path"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/store"
)

type kept struct{}

func Register(registry *backup.Registry) {
	registry.Register(kept{})
}

// The pets every profile shares: the person's own, hatched or taken from their files, which no download brings back; the downloaded ones
// left out, as the record of where each came from is kept and they are fetched again after a restore; the hatches under way, whose
// pictures cost money to draw again; and how the windows last drew the pet, which only this computer's windows say
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: path.Join(store.Folder, store.Mine), Shared: true, Kind: backup.Data, Title: "Pets"},
		{Path: path.Join(store.Folder, store.Downloaded), Shared: true, Kind: backup.Never},
		{Path: path.Join(store.Folder, store.Record), Shared: true, Kind: backup.State},
		{Path: path.Join(store.Folder, store.Hatching), Shared: true, Kind: backup.Data, Title: "Pets being hatched"},
		{Path: path.Join(store.Folder, store.DrawnRecord), Shared: true, Kind: backup.Never},
	}
}
