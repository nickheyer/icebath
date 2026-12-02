package provider

import "github.com/nickheyer/icebath/v2/internal/provider"

func Register(host *provider.Provider) *provider.Registry {
	registry := new(provider.Registry)
	host.Register(registry)
	return registry
}
