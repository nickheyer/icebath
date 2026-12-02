package extensions

import "github.com/nickheyer/icebath/internal/extensions"

func Register(host *extensions.Extensions) *extensions.Registry {
	registry := new(extensions.Registry)
	host.Register(registry)
	return registry
}
