package app

import (
	browserv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/browser/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/browser/v1/browserv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// Pages inside Browser that a search of Settings finds: the page of each service that opens pages. Listing the services asks each browser
// that holds pages of its own how it stands, which takes time, so they come as last read while they are read again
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
