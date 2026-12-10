package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps returns the profile extensions, project extensions, and per-project extension approvals and settings.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "extensions", Title: "Extensions"},
		{Path: "extension-data", Title: "Extension data"},
		{Path: "project-extensions.json", Kind: backup.State},
	}
}
