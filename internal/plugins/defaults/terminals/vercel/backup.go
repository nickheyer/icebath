package vercel

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// The snapshots Vercel keeps of the profile's sandboxes, by the ids a sandbox starts again from
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "vercel_sandbox_snapshots.json", Kind: backup.State, Title: "Sandbox images"}}
}
