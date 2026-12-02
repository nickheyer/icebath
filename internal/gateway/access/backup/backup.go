package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// The people the profile let write to its chat apps and the pairing codes it gave
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "pairing", Kind: backup.State, Title: "Who may write"}}
}
