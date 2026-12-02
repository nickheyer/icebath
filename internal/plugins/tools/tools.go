package tools

import "github.com/nickheyer/icebath/v2/internal/tools"

func Register(host *tools.Tools) *tools.Registry {
	registry := new(tools.Registry)
	host.Register(registry)
	return registry
}
