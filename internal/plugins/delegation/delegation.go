package delegation

import "github.com/nickheyer/icebath/v2/internal/delegation"

func Register(host *delegation.Delegation) *delegation.Registry {
	registry := new(delegation.Registry)
	host.Register(registry)
	return registry
}
