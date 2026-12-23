package onepassword

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// Keeps excludes the 1Password secret cache from backups because cached values are re-fetched from 1Password.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "op_cache.json", Kind: backup.Never}}
}
