package migrate

import "github.com/nickheyer/icebath/internal/migrate"

func Register(host *migrate.Migrate) *migrate.Registry {
	registry := new(migrate.Registry)
	host.Register(registry)
	return registry
}
