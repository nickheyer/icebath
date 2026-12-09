package app

import (
	terminalv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// sandboxPages lists the pages inside Sandbox that a Settings search finds: one page for each place where commands run. Reading the places
// probes this computer for container programs and takes time, so Remembered returns the pages from the last read while it reads them again.
// A failed read returns nil and keeps the last pages. An option with a picker that opens a separate page, such as Key proxy, is not a page
// here: the search finds that option, and the page is the option control.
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
