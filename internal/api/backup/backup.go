package backup

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/api"
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps returns the API state files included in profile backups, excluding transient replay caches.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "api/state.json", Kind: backup.State, Title: "API sessions"},
		{Path: "api/responses", Title: "API sessions"},
		{Path: "api/replays", Kind: backup.Never},
	}
}

// Hold takes the lock of cfg's profile's API state while a backup copies it or a restore puts it back: the index names the response
// bodies beside it, which every write of the index writes or sweeps.
func (kept) Hold(ctx context.Context, cfg *config.Config, _ backup.Kept) (func(), error) {
	return api.HoldState(ctx, cfg)
}
