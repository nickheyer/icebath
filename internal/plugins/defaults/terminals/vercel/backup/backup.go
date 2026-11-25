package backup

import (
	"github.com/nickheyer/icebath/internal/backup"
	"github.com/nickheyer/icebath/internal/config"
)

type kept struct{}

func Register(registry *backup.Registry) {
	registry.Register(kept{})
}

// The snapshots Vercel keeps of the profile's sandboxes, by the ids a sandbox starts again from
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "vercel_sandbox_snapshots.json", Kind: backup.State, Title: "Sandbox images"}}
}
