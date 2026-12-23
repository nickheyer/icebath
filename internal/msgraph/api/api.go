package api

import (
	"net/http"

	"github.com/lotekrelay/icebath/v2/internal/api"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/msgraph"
	msgraphconfig "github.com/lotekrelay/icebath/v2/internal/msgraph/config"
)

// Register mounts unauthenticated Microsoft Graph webhook and health HTTP routes; requests authenticate via subscription secrets and IP allowlists.
func Register(host *api.API, graph *msgraph.Graph) {
	host.Register(routes{graph: graph})
}

type routes struct {
	graph *msgraph.Graph
}

func (r routes) Routes() []api.Route {
	return []api.Route{
		{Name: "msgraph_notify_post", Method: http.MethodPost, Path: msgraphconfig.NotifyPath, Handle: r.notified, Open: true},
		{Name: "msgraph_notify_get", Method: http.MethodGet, Path: msgraphconfig.NotifyPath, Handle: r.notified, Open: true},
		{Name: "msgraph_health", Method: http.MethodGet, Path: "/api/msgraph/health", Handle: r.health, Open: true},
	}
}

func (r routes) notified(w http.ResponseWriter, request *http.Request, cfg *config.Config) error {
	r.graph.Serve(w, request, cfg)
	return nil
}

func (r routes) health(w http.ResponseWriter, request *http.Request, cfg *config.Config) error {
	status, body := r.graph.Health(cfg, request)
	if body == nil {
		w.WriteHeader(status)
		return nil
	}
	api.Write(w, status, body)
	return nil
}
