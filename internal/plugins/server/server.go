package server

import "github.com/nickheyer/icebath/v2/internal/server"

func Register(host *server.Server) *server.Registry {
	registry := new(server.Registry)
	host.Register(registry)
	return registry
}
