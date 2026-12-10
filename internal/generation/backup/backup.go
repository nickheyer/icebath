package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps returns the generated media cache directory for backup inclusion.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: generation.Generated, Title: "Generated images and videos"}}
}
