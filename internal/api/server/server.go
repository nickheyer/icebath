package server

import (
	"net/http"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/api"
	"github.com/lotekrelay/icebath/v2/internal/server"
)

type service struct {
	api *api.API
}

func Register(srv *server.Server, host *api.API) {
	srv.Register(&service{api: host})
}

// Mount is a no-op because the HTTP API exposes raw HTTP routes rather than Connect RPC services.
func (s *service) Mount(*connect.Server) {}

// Routes mounts the HTTP API endpoints onto mux with profile API key middleware.
func (s *service) Routes(mux *http.ServeMux, keyed func(http.Handler) http.Handler) {
	s.api.Mount(mux, keyed)
}
