package backup

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/remote"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps declares the saved server of each profile, whose address carries the password of that server, as a secret.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: remote.File, Kind: backup.Secret, Title: "Server for this profile"}}
}
