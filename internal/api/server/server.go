package server

import (
	"net/http"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/api"
	"github.com/nickheyer/icebath/v2/internal/server"
)

type service struct {
	api *api.API
}

func Register(srv *server.Server, host *api.API) {
	srv.Register(&service{api: host})
}

// Mount does nothing: programs reach the agent through the API's own routes, so the API does not mount any service.
func (s *service) Mount(*connect.Server) {}

// Serves the routes of the API beside the services, under the key of the profile a request names but for those open to anyone
func (s *service) Routes(mux *http.ServeMux, keyed func(http.Handler) http.Handler) {
	s.api.Mount(mux, keyed)
}
