package botdesktop

import "github.com/nickheyer/icebath/v2/internal/botdesktop"

func Register(host *botdesktop.Desktop) *botdesktop.Registry {
	registry := new(botdesktop.Registry)
	host.Register(registry)
	return registry
}
