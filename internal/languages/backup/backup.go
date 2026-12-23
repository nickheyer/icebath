package backup

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/languages"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps returns the profile's user-written language catalog folder for full backups.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: languages.Folder, Kind: backup.Data, Title: "Language catalogs"}}
}
