package app

import (
	mcpconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	mcpv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/mcp/v1/mcpv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// serverPages lists the MCP server pages that a Settings search finds, one page per server. Listing the servers reads the catalog and the
// extension servers from disk, which takes time, so serverPages returns the last list it read while it reads the list again
func serverPages(kit *tui.Kit, service mcpv1connect.McpServiceClient, name string) []tui.Page {
	return tui.Remembered(Screen+":"+name, func() []tui.Page {
		response, err := service.List(kit.Env.Ctx, &mcpv1.ListRequest{Profile: name})
		if err != nil {
			return nil
		}
		pages := []tui.Page{}
		for _, server := range response.GetServers() {
			pages = append(pages, tui.Page{Title: plain(server.GetName()), About: "An MCP server reached by " + plain(server.GetTransport()),
				Words: server.GetExtension(), Argument: server.GetName(), Keys: []string{mcpconfig.Servers + "." + server.GetName() + "."}})
		}
		return pages
	})
}
