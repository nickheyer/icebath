package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// The subscriptions of Microsoft Graph with the secret each carries and the keys that decrypt resource data, which a backup holds as
// credentials, and the notifications taken lately, which only this computer's receiver reads
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "msgraph", Kind: backup.Secret, Title: "Microsoft Graph"},
		{Path: "msgraph/receipts.json", Kind: backup.Never},
	}
}
