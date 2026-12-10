package app

import (
	"strings"

	lspconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/lsp/config"
	lspv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/lsp/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/lsp/v1/lspv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// Returns searchable subpages for each language server, using cached status while refreshing.
func serverPages(kit *tui.Kit, service lspv1connect.LspServiceClient, name string) []tui.Page {
	return tui.Remembered(Screen+":"+name, func() []tui.Page {
		response, err := service.Status(kit.Env.Ctx, &lspv1.StatusRequest{Profile: name})
		if err != nil {
			return nil
		}
		pages := []tui.Page{}
		for _, server := range response.GetServers() {
			pages = append(pages, tui.Page{Title: server.GetId(), About: server.GetDescription(), Words: strings.Join(server.GetExtensions(), " "),
				Argument: server.GetId(), Keys: []string{lspconfig.Servers + "." + server.GetId() + "."}})
		}
		return pages
	})
}
