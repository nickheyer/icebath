package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps lists the app styles that the profile keeps. The last background for each terminal on this computer, what each terminal draws,
// and the windows that the app had open when it last ran stay on this computer only: no backup takes them and no restore replaces them
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "styles", Title: "Styles"}, {Path: "terminal-backgrounds.json", Shared: true, Kind: backup.Never},
		{Path: "terminal-graphics.json", Shared: true, Kind: backup.Never}, {Path: "layouts.json", Shared: true, Kind: backup.Never}}
}
