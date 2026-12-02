package memory

import "github.com/nickheyer/icebath/v2/internal/memory"

func Register(host *memory.Memory) *memory.Registry {
	registry := new(memory.Registry)
	host.Register(registry)
	return registry
}
