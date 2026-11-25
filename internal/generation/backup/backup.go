package backup

import (
	"github.com/nickheyer/icebath/internal/backup"
	"github.com/nickheyer/icebath/internal/config"
	"github.com/nickheyer/icebath/internal/generation"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// The images and videos the services made for the profile
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: generation.Generated, Title: "Images and videos made"}}
}
