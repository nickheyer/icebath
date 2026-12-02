package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// The styles of the app the profile keeps; the background each terminal of this computer had last, what each draws, and the windows the
// app had as it was last quit are of this computer alone
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "styles", Title: "Styles"}, {Path: "terminal-backgrounds.json", Shared: true, Kind: backup.Never},
		{Path: "terminal-graphics.json", Shared: true, Kind: backup.Never}, {Path: "windows.json", Shared: true, Kind: backup.Never}}
}
