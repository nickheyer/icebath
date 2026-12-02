package setup

import "github.com/nickheyer/icebath/v2/internal/setup"

func Register(host *setup.Setup) *setup.Registry {
	registry := new(setup.Registry)
	host.Register(registry)
	return registry
}
