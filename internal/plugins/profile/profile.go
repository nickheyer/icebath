package profile

import "github.com/nickheyer/icebath/v2/internal/profile"

func Register(host *profile.Profiles) *profile.Registry {
	registry := new(profile.Registry)
	host.Register(registry)
	return registry
}
