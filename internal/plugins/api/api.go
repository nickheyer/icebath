package api

import "github.com/nickheyer/icebath/v2/internal/api"

func Register(host *api.API) *api.Registry {
	registry := new(api.Registry)
	host.Register(registry)
	return registry
}
