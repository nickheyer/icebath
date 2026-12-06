package ironproxy

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// What the egress proxy of the profile keeps: its settings, its certificate and the keys it hands the services on the profile's behalf
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "proxy", Kind: backup.Secret, Title: "Egress proxy"}}
}
