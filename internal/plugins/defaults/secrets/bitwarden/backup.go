package bitwarden

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// Keeps excludes transient Bitwarden Secrets Manager caches from backups, since they are fetched again on demand.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "bws_cache.json", Kind: backup.Never},
		{Path: "bws_cache.enc.json", Kind: backup.Never},
	}
}
