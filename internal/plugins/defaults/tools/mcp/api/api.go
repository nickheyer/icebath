package api

import (
	"github.com/lotekrelay/icebath/v2/internal/api"
	"github.com/lotekrelay/icebath/v2/internal/config"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	mcpserver "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/server"
)

// Register tells the HTTP API about the MCP endpoint the server facet serves on the server's listener, so /v1/capabilities lists it.
func Register(registry *api.Registry) {
	registry.Register(endpoint{})
}

// endpoint describes the MCP endpoint to the HTTP API. The server facet mounts its routes itself, so it gives the API none.
type endpoint struct{}

func (endpoint) Routes() []api.Route {
	return nil
}

// Advertised describes the MCP endpoint of cfg's profile for /v1/capabilities: the path it answers at (also under /p/<profile>), the
// transport it speaks, and whether the profile answers MCP clients there.
func (endpoint) Advertised(cfg *config.Config) map[string]map[string]any {
	return map[string]map[string]any{"mcp": {"method": "POST, GET, DELETE", "path": mcpserver.Path, "transport": "streamable_http",
		"enabled": cfg.GetBool(mcpconfig.ServeEnabled)}}
}
