package backup

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps marks Microsoft Graph subscriptions and decryption keys as secrets in backups, excluding transient deduplication receipts.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "msgraph", Kind: backup.Secret, Title: "Microsoft Graph"},
		{Path: "msgraph/receipts.json", Kind: backup.Never},
	}
}
