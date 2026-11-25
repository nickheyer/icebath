package gateway

import "github.com/nickheyer/icebath/internal/gateway"

func Register(host *gateway.Gateway) *gateway.Registry {
	registry := new(gateway.Registry)
	host.Register(registry)
	return registry
}
