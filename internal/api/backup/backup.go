package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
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
