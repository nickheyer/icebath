package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps excludes the profile's agent desktop folder from every backup, because its browser has the desktop's cookies and saved passwords.
// It also excludes the installed desktop package record, because that record describes this computer.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "bot-desktop", Kind: backup.Never}, {Path: "bot-desktop-packages.txt", Shared: true, Kind: backup.Never}}
}
