package acp

import "github.com/nickheyer/icebath/internal/acp"

func Register(host *acp.ACP) *acp.Registry {
	registry := new(acp.Registry)
	host.Register(registry)
	return registry
}
