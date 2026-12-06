package shellhooks

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/folders"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/hooks"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// The shell hooks the user allowed to run, the hook folders the user dropped in for the profile and for every profile, and the record
// of the hooks' last runs, which only this computer's processes read
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: hooks.AllowlistFile, Kind: backup.State, Title: "Shell hooks allowed"},
		{Path: folders.Root, Kind: backup.Data, Title: "Hook folders"},
		{Path: folders.Root, Shared: true, Kind: backup.Data, Title: "Hook folders of every profile"},
		{Path: hooks.RunsFile, Kind: backup.Never},
	}
}
