package backup

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps returns the pairing state directory containing approved users and issued pairing codes.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "pairing", Kind: backup.State, Title: "Allowed chat users"}}
}
