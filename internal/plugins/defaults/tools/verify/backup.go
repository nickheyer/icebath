package verify

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// The evidence the agent gathered that its work holds, one database the verify tools open for each call
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "verification_evidence.db", Kind: backup.State, Database: true, Title: "Verification evidence"}}
}
