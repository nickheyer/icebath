package app

import (
	secretsconfig "github.com/nickheyer/icebath/v2/internal/secrets/config"
	secretsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/secrets/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/secrets/v1/secretsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// storePages builds searchable settings pages for store ordering, individual stores, parts, and variables.
func storePages(kit *tui.Kit, service secretsv1connect.SecretServiceClient, stores []Store, name string) []tui.Page {
	response, err := service.Sources(kit.Env.Ctx, &secretsv1.SourcesRequest{Profile: name, Bare: true})
	if err != nil {
		return nil
	}
	pages := []tui.Page{{Title: "Order", About: "Priority order for secret stores", Words: "order first store", Argument: OrderOf,
		Keys: []string{secretsconfig.Sources}}}
	for _, source := range response.GetSources() {
		label, store := source.GetLabel(), source.GetName()
		for _, own := range stores {
			if own.Source != store {
				continue
			}
			for _, part := range own.Parts {
				pages = append(pages, tui.Page{Title: part.Title, Trail: []string{label}, About: label + " settings section", Argument: store + ":" + part.Section,
					Keys: []string{part.Section + "."}})
			}
		}
		pages = append(pages, tui.Page{Title: label, About: "Secret store settings", Words: store, Argument: store, Keys: []string{source.GetSection() + "."}})
		if source.GetShape() == "mapped" {
			pages = append(pages, tui.Page{Title: "Variables", Trail: []string{label}, About: "Variables loaded from " + label, Words: "references",
				Argument: store + VariablesOf, Keys: []string{secretsconfig.Of(store, secretsconfig.Env)}})
		}
	}
	return pages
}
