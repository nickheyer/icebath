package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// The extensions the profile installed and what each keeps of its own, those of projects among them, and what the person said of the
// extensions of projects with their settings
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "extensions", Title: "Extensions"},
		{Path: "extension-data", Title: "Data of extensions"},
		{Path: "project-extensions.json", Kind: backup.State},
	}
}
