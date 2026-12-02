package peers

import "github.com/nickheyer/icebath/v2/internal/peers"

func Register(host *peers.Peers) *peers.Registry {
	registry := new(peers.Registry)
	host.Register(registry)
	return registry
}
