package debug

import "github.com/nickheyer/icebath/internal/debug"

func Register(host *debug.Debug) *debug.Registry {
	registry := new(debug.Registry)
	host.Register(registry)
	return registry
}
