package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// The server the profile is set to use, with the password it reaches it with
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "server.bin", Kind: backup.Secret, Title: "Server"}}
}
