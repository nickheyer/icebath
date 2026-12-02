package backup

import "github.com/nickheyer/icebath/v2/internal/backup"

func Register(host *backup.Backup) *backup.Registry {
	registry := new(backup.Registry)
	host.Register(registry)
	return registry
}
