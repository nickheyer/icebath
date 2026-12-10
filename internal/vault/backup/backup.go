package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps includes the encrypted vault in backups while excluding vault.key so archives never contain both.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "vault", Kind: backup.Secret, Title: "Vault"},
		{Path: "vault/vault.key", Kind: backup.Never},
	}
}
