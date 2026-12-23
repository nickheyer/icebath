package backup

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps registers the shared projects.json state file for backup.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "projects.json", Shared: true, Kind: backup.State, Title: "Projects"}}
}
