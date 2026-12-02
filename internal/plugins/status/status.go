package status

import "github.com/nickheyer/icebath/v2/internal/status"

func Register(host *status.Status) *status.Registry {
	registry := new(status.Registry)
	host.Register(registry)
	return registry
}
