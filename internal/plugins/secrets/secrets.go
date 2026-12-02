package secrets

import "github.com/nickheyer/icebath/v2/internal/secrets"

func Register(host *secrets.Secrets) *secrets.Registry {
	registry := new(secrets.Registry)
	host.Register(registry)
	return registry
}
