package gateway

import "github.com/nickheyer/icebath/v2/internal/gateway"

func Register(host *gateway.Gateway) *gateway.Registry {
	registry := new(gateway.Registry)
	host.Register(registry)
	return registry
}
