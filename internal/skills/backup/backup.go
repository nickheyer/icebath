package backup

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// User skills, hub/curator metadata, curator backups, and pending skill or memory changes for approval.
// Plugin-installed skills are copied again from plugins, skill or queue lock files belong to active processes, the record of the last
// sync that changed nothing describes this computer's files only, and the record of copies under way names copies that a restored tree
// does not hold, so putting one back would have the next start remove restored skills.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "skills", Title: "Skills"},
		{Path: "skills/.locks", Kind: backup.Never},
		{Path: "skills/.bundled_synced", Kind: backup.Never},
		{Path: "skills/.bundled_copying", Kind: backup.Never},
		{Path: ".curator_backups", Title: "Copies of skills"},
		{Path: "pending", Kind: backup.State},
		{Path: "pending/*/.lock", Kind: backup.Never},
		{Path: "plugin-skills", Shared: true, Kind: backup.Never},
	}
}
