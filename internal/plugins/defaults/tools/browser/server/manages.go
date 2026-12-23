package server

import (
	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/browser/v1/browserv1connect"
)

// Manages names this service as the one that connects the agent to a browser that is already open.
func (s *service) Manages() map[string]*config.Domain {
	return map[string]*config.Domain{browserconfig.CDPURL: {Domain: "browser", Service: browserv1connect.BrowserServiceName,
		RPCs: []string{"Status", "Connect", "Disconnect"}, Label: "Browser"}}
}
