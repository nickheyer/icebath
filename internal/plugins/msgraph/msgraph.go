package msgraph

import "github.com/nickheyer/icebath/v2/internal/msgraph"

func Register(host *msgraph.Graph) *msgraph.Registry {
	registry := new(msgraph.Registry)
	host.Register(registry)
	return registry
}
