package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// A stop in force, of everything in the folder every profile shares and of a profile in its own: what a backup restores holds as it held
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "paused.json", Shared: true, Kind: backup.State, Title: "Emergency stop"},
		{Path: "paused.json", Kind: backup.State, Title: "Emergency stop"},
	}
}
