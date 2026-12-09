package app

import (
	"strings"

	generatev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/generate/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/generate/v1/generatev1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// servicePages returns the pages inside Images or Videos that a Settings search finds. Each service gets a page with the settings in its
// section and its API key. The request is bare, so icebath does not check any account status.
func servicePages(kit *tui.Kit, service generatev1connect.GenerateServiceClient, k kind, name string) []tui.Page {
	response, err := service.List(kit.Env.Ctx, &generatev1.ListRequest{Profile: name, Kind: k.proto, Bare: true})
	if err != nil {
		return nil
	}
	var pages []tui.Page
	for _, s := range response.GetServices() {
		page := tui.Page{Title: s.GetTitle(), About: "A service that makes " + k.noun, Words: s.GetName() + " " + s.GetDescription(), Argument: s.GetName(),
			Keys: []string{s.GetSection() + "."}}
		// The page lists the API key only when the key sits in this area. A key in another area, such as the FAL key under Images,
		// shows on the page for that area.
		if key := s.GetKey(); strings.HasPrefix(key, k.area+".") {
			page.Keys = append(page.Keys, key)
		}
		pages = append(pages, page)
	}
	return pages
}
