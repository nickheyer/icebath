package backup

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

type kept struct{}

// Register registers the key files sign-ins keep for the accounts of a profile with the backups.
func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps keeps the keys folder of the profile, where sign-ins keep the key files users hand over, as secrets: left out of bare archives
// and restored readable by the user alone.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: provider.Keys, Kind: backup.Secret, Title: "Provider key files"}}
}
