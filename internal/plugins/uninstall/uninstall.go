package uninstall

import "github.com/nickheyer/icebath/internal/uninstall"

func Register(host *uninstall.Uninstall) *uninstall.Registry {
	registry := new(uninstall.Registry)
	host.Register(registry)
	return registry
}
