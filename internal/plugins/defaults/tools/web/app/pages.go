package app

import (
	webconfig "github.com/nickheyer/icebath/v2/internal/web/config"
	webv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/web/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/web/v1/webv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// BlockedOf is the web search screen argument that opens the blocked sites page
const BlockedOf = "blocked"

// servicePages returns searchable Settings pages for each backend and the Blocklist.
func servicePages(kit *tui.Kit, service webv1connect.WebServiceClient, name string) []tui.Page {
	pages := kit.Remembered(Screen+":"+name, func() []tui.Page {
		response, err := service.List(kit.Env.Ctx, &webv1.ListRequest{Profile: name})
		if err != nil {
			return nil
		}
		out := []tui.Page{}
		for _, backend := range response.GetBackends() {
			page := tui.Page{Title: backend.GetTitle(), Words: backend.GetName(), Argument: backend.GetName()}
			if backend.GetSection() != "" {
				page.Keys = []string{backend.GetSection() + "."}
			}
			out = append(out, page)
		}
		return out
	})
	return append(pages, tui.Page{Title: "Blocklist", About: "Sites that web tools refuse to open", Words: "blocked sites", Argument: BlockedOf,
		Keys: []string{webconfig.Blocklist + "."}})
}
