package contexts

import "github.com/nickheyer/icebath/v2/internal/contexts"

func Register(host *contexts.Contexts) *contexts.Registry {
	registry := new(contexts.Registry)
	host.Register(registry)
	return registry
}
