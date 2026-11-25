package projects

import "github.com/nickheyer/icebath/internal/projects"

func Register(host *projects.Projects) *projects.Registry {
	registry := new(projects.Registry)
	host.Register(registry)
	return registry
}
