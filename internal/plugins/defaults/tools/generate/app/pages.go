package app

import (
	"strings"

	generatev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/generate/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/generate/v1/generatev1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// servicePages returns searchable Settings pages for each service under Images or Videos without querying account status.
func servicePages(kit *tui.Kit, service generatev1connect.GenerateServiceClient, k kind, name string) []tui.Page {
	response, err := service.List(kit.Env.Ctx, &generatev1.ListRequest{Profile: name, Kind: k.proto, Bare: true})
	if err != nil {
		return nil
	}
	var pages []tui.Page
	for _, s := range response.GetServices() {
		page := tui.Page{Title: s.GetTitle(), About: "Service for generating " + k.noun, Words: s.GetName() + " " + s.GetDescription(), Argument: s.GetName(),
			Keys: []string{s.GetSection() + "."}}
		// Include the API key only when it belongs to this area; shared keys appear on their owning area's page.
		if key := s.GetKey(); strings.HasPrefix(key, k.area+".") {
			page.Keys = append(page.Keys, key)
		}
		pages = append(pages, page)
	}
	return pages
}
