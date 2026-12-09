package app

import (
	browserv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/browser/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/browser/v1/browserv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// servicePages lists the Browser pages that a Settings search finds: a page for each service that opens pages. Listing the services asks
// every browser with its own pages for its state, which takes time, so servicePages returns the pages from the last reading and reads them
// again in the background.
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
