package app

import (
	terminalv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// sandboxPages returns the Settings search pages for each command backend, using Remembered to return cached pages while probing the host asynchronously.
func sandboxPages(kit *tui.Kit, service terminalv1connect.BackendServiceClient, name string) []tui.Page {
	return tui.Remembered("sandbox:"+name, func() []tui.Page {
		response, err := service.Backends(kit.Env.Ctx, &terminalv1.BackendsRequest{Profile: name})
		if err != nil {
			return nil
		}
		pages := []tui.Page{}
		for _, place := range response.GetBackends() {
			page := tui.Page{Title: place.GetTitle(), About: place.GetAbout(), Words: place.GetName(), Argument: place.GetName()}
			if place.GetSection() != "" {
				page.Keys = []string{place.GetSection() + "."}
			}
			pages = append(pages, page)
		}
		return pages
	})
}
