package programs

import packagesapp "github.com/nickheyer/icebath/v2/internal/packages/app"

func Register(host *packagesapp.Programs) *packagesapp.Registry {
	registry := new(packagesapp.Registry)
	host.Register(registry)
	return registry
}
