package backup

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps returns the profile extensions, extension data, per-project extension approvals and settings, and the records icebath keeps about
// each extension, whose OAuth sign-ins make them credentials.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "extensions", Title: "Extensions"},
		{Path: "extension-data", Title: "Extension data"},
		{Path: "project-extensions.json", Kind: backup.State},
		{Path: "extension-state", Kind: backup.Secret, Title: "Extension sign-ins"},
	}
}
