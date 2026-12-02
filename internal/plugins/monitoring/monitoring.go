package monitoring

import "github.com/nickheyer/icebath/v2/internal/monitoring"

func Register(host *monitoring.Monitoring) *monitoring.Registry {
	registry := new(monitoring.Registry)
	host.Register(registry)
	return registry
}
