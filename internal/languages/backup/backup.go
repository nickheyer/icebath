package backup

import (
	"github.com/nickheyer/icebath/internal/backup"
	"github.com/nickheyer/icebath/internal/config"
	"github.com/nickheyer/icebath/internal/languages"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// The profile's own catalogs, which the person or a translator wrote, kept by every full backup
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: languages.Folder, Kind: backup.Data, Title: "Language catalogs"}}
}
