package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// The profile's own skills with what the hub and the curator keep of them, and the copies the curator took; the changes to skills and
// to the agent's notes held for approval, which a restore must bring back for the person to answer; the skills plugins bring are copied in
// again from the plugins, and the locks of the skills folder and of the queues belong to the icebaths running now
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
