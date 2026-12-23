package spotify

import (
	"path"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/spotify/account"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// Backs up the profile's Spotify credentials while excluding locally generated loopback certificates
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: path.Join(account.Folder, account.File), Kind: backup.Secret, Title: "Spotify sign-in"},
		{Path: path.Join(account.Folder, account.Certs), Kind: backup.Never},
	}
}
