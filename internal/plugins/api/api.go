package api

import "github.com/nickheyer/icebath/internal/api"

func Register(host *api.API) *api.Registry {
	registry := new(api.Registry)
	host.Register(registry)
	return registry
}
