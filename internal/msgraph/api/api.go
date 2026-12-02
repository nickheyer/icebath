package api

import (
	"net/http"

	"github.com/nickheyer/icebath/v2/internal/api"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/msgraph"
	msgraphconfig "github.com/nickheyer/icebath/v2/internal/msgraph/config"
)

// Microsoft posts the change notifications of a profile's subscriptions, and the news of the subscriptions themselves, to the API, which
// takes them without the API's key: each proves itself by the secret of its subscription, and a new subscription's address is checked by
// its validation token first. The health route tells whether the receiver takes them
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
