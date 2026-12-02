package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// The profile's vault, kept encrypted, and where its key is; a key kept in a file beside the vault never goes into a backup, so no archive
// carries the vault and what opens it together
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "vault", Kind: backup.Secret, Title: "Vault"},
		{Path: "vault/vault.key", Kind: backup.Never},
	}
}
