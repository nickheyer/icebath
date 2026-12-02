package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// The notes the agent keeps of the profile, read again whenever their files change
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "memories", Kind: backup.State, Title: "Memory"}}
}
