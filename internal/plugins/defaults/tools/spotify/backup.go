package spotify

import (
	"path"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/account"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// The Spotify sign-in of the profile, and the certificate an https redirect is served with, which this computer makes again
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: path.Join(account.Folder, account.File), Kind: backup.Secret, Title: "Spotify sign-in"},
		{Path: path.Join(account.Folder, account.Certs), Kind: backup.Never},
	}
}
