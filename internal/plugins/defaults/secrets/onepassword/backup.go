package onepassword

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// The values 1Password supplied, cached for a while, which no backup carries off: they are read from 1Password again
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "op_cache.json", Kind: backup.Never}}
}
