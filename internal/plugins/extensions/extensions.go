package extensions

import "github.com/nickheyer/icebath/v2/internal/extensions"

func Register(host *extensions.Extensions) *extensions.Registry {
	registry := new(extensions.Registry)
	host.Register(registry)
	return registry
}
