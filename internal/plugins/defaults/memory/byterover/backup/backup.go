package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(registry *backup.Registry) {
	registry.Register(kept{})
}

// What ByteRover remembers for the profile, kept in its folder
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "byterover", Kind: backup.State, Title: "ByteRover memory"}}
}
