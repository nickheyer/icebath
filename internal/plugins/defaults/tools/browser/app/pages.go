package app

import (
	browserv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/browser/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/browser/v1/browserv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// servicePages returns cached search pages for browser services and refreshes them in the background.
func servicePages(kit *tui.Kit, service browserv1connect.BrowserServiceClient, name string) []tui.Page {
	return tui.Remembered(Screen+":"+name, func() []tui.Page {
		response, err := service.Services(kit.Env.Ctx, &browserv1.ServicesRequest{Profile: name})
		if err != nil {
			return nil
		}
		pages := []tui.Page{}
		for _, place := range response.GetServices() {
			page := tui.Page{Title: place.GetTitle(), Words: place.GetName(), Argument: place.GetName()}
			if place.GetSection() != "" {
				page.Keys = []string{place.GetSection() + "."}
			}
			pages = append(pages, page)
		}
		return pages
	})
}
