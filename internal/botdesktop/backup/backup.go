package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// The profile's own screen keeps a browser of its own, with its cookies and saved passwords, which no backup carries off
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "bot-desktop", Kind: backup.Never}}
}
