package security

import "github.com/nickheyer/icebath/internal/security"

func Register(host *security.Security) *security.Registry {
	registry := new(security.Registry)
	host.Register(registry)
	return registry
}
