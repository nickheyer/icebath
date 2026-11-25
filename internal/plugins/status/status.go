package status

import "github.com/nickheyer/icebath/internal/status"

func Register(host *status.Status) *status.Registry {
	registry := new(status.Registry)
	host.Register(registry)
	return registry
}
