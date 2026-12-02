package generation

import "github.com/nickheyer/icebath/v2/internal/generation"

func Register(host *generation.Generation) *generation.Registry {
	registry := new(generation.Registry)
	host.Register(registry)
	return registry
}
