package server

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/web/v1/webv1connect"
)

// Manages names this service as the one that chooses the web search services and their plans.
func (s *service) Manages() map[string]*config.Domain {
	chosen := &config.Domain{Domain: "web", Service: webv1connect.WebServiceName, RPCs: []string{"List", "Choose"}, Label: "Web search"}
	return map[string]*config.Domain{
		webconfig.Backend:        chosen,
		webconfig.SearchBackend:  chosen,
		webconfig.ExtractBackend: chosen,
		webconfig.ProviderTier:   chosen,
	}
}
