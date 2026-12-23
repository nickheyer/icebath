package verify

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// Keeps registers the verification evidence SQLite database for backup.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "verification_evidence.db", Kind: backup.State, Database: true, Title: "Verification evidence"}}
}
