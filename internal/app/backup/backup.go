package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps includes profile styles in backups and marks local terminal state and window layouts as non-portable.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "styles", Title: "Styles"}, {Path: "terminal-backgrounds.json", Shared: true, Kind: backup.Never},
		{Path: "terminal-graphics.json", Shared: true, Kind: backup.Never}, {Path: "layouts.json", Shared: true, Kind: backup.Never}}
}
