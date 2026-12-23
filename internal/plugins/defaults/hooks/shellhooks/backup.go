package shellhooks

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/folders"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/hooks"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// Keeps returns backup policies for the hook allowlist, profile and shared hook folders, and local run records.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: hooks.AllowlistFile, Kind: backup.State, Title: "Shell hooks allowed"},
		{Path: folders.Root, Kind: backup.Data, Title: "Hook folders"},
		{Path: folders.Root, Shared: true, Kind: backup.Data, Title: "Shared hook folders"},
		{Path: hooks.RunsFile, Kind: backup.Never},
	}
}
