package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// What updates keep in the folder every profile shares: the receipts and the log of the updates, and what an update owes the new program
// at its first start, which every backup holds so a restore never loses it
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "updates", Shared: true, Title: "Update history"},
		{Path: "updates/owed", Shared: true, Kind: backup.State},
	}
}
