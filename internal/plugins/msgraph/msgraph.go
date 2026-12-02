package msgraph

import "github.com/nickheyer/icebath/internal/msgraph"

func Register(host *msgraph.Graph) *msgraph.Registry {
	registry := new(msgraph.Registry)
	host.Register(registry)
	return registry
}
