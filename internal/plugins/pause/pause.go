package pause

import "github.com/nickheyer/icebath/v2/internal/pause"

func Register(host *pause.Pause) *pause.Registry {
	registry := new(pause.Registry)
	host.Register(registry)
	return registry
}
