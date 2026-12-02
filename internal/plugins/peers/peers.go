package peers

import "github.com/nickheyer/icebath/internal/peers"

func Register(host *peers.Peers) *peers.Registry {
	registry := new(peers.Registry)
	host.Register(registry)
	return registry
}
