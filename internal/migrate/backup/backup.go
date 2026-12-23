package backup

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps returns the profile import record and saved-files directory for backup.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: profile.ImportRecord, Kind: backup.State},
		{Path: "migrate", Kind: backup.Data, Title: "Imported setups"},
	}
}
