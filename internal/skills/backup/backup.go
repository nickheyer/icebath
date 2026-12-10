package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// User skills, hub/curator metadata, curator backups, and pending skill or memory changes for approval.
// Plugin-installed skills are copied again from plugins, and skill or queue lock files belong to active processes.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "skills", Title: "Skills"},
		{Path: "skills/.locks", Kind: backup.Never},
		{Path: ".curator_backups", Title: "Copies of skills"},
		{Path: "pending", Kind: backup.State},
		{Path: "pending/*/.lock", Kind: backup.Never},
		{Path: "plugin-skills", Shared: true, Kind: backup.Never},
	}
}
