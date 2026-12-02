package monitoring

import "github.com/nickheyer/icebath/internal/monitoring"

func Register(host *monitoring.Monitoring) *monitoring.Registry {
	registry := new(monitoring.Registry)
	host.Register(registry)
	return registry
}
