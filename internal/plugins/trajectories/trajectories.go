package trajectories

import "github.com/nickheyer/icebath/internal/trajectories"

func Register(host *trajectories.Trajectories) *trajectories.Registry {
	registry := new(trajectories.Registry)
	host.Register(registry)
	return registry
}
