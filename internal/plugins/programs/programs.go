package programs

import packagesapp "github.com/nickheyer/icebath/internal/packages/app"

func Register(host *packagesapp.Programs) *packagesapp.Registry {
	registry := new(packagesapp.Registry)
	host.Register(registry)
	return registry
}
