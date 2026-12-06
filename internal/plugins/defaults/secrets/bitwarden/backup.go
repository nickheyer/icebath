package bitwarden

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// The values Bitwarden supplied, cached for a while, which no backup carries off: they are read from Bitwarden again
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "bws_cache.json", Kind: backup.Never},
		{Path: "bws_cache.enc.json", Kind: backup.Never},
	}
}
