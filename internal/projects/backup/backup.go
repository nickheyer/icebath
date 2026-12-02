package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// The projects every profile shares, read again whenever their file changes
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "projects.json", Shared: true, Kind: backup.State, Title: "Projects"}}
}
