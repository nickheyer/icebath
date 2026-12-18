package app

import (
	"strconv"

	profileconfig "github.com/nickheyer/icebath/v2/internal/profile/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// rememberKey builds a profile-scoped Remembered cache key, resolving the active profile when name is empty.
func rememberKey(kit *tui.Kit, prefix, name string) string {
	if name == "" && kit.Env != nil && kit.Env.Settings != nil {
		raw := kit.Env.Settings()[profileconfig.Active]
		if unquoted, err := strconv.Unquote(raw); err == nil {
			name = unquoted
		} else {
			name = raw
		}
	}
	return prefix + ":" + name
}

// providerPages returns Settings search entries for providers, plugin subpages, and accounts, caching previous results during refresh.
func providerPages(kit *tui.Kit, service providerv1connect.ProviderServiceClient, kept *names, connectors []Connector, name string) []tui.Page {
	return kit.Remembered(rememberKey(kit, Screen, name), func() []tui.Page {
		listed, err := service.List(kit.Env.Ctx, &providerv1.ListRequest{Profile: name})
		if err != nil {
			return nil
		}
		kept.keep(name, listed.GetProviders())
		pages := []tui.Page{}
		bySpec := map[string][]Page{}
		seenSpec := map[string]bool{}
		for _, c := range connectors {
			bySpec[c.Spec] = append(bySpec[c.Spec], c.Pages...)
		}
		for _, entry := range listed.GetProviders() {
			seenSpec[entry.GetSpec()] = true
			key := providerconfig.Key + "." + entry.GetName()
			pages = append(pages, tui.Page{Title: entry.GetDisplayName(), About: entry.GetStanding(), Words: entry.GetName() + " " + entry.GetSpec(),
				Argument: LoginsOf + entry.GetName(), Keys: []string{key + "."}})
			for _, pg := range bySpec[entry.GetSpec()] {
				if len(pg.Keys) > 0 {
					pages = append(pages, tui.Page{Title: pg.Title, Trail: []string{entry.GetDisplayName()},
						About: pg.About, Argument: PageOf + entry.GetSpec() + ":" + pg.Title, Keys: pg.Keys})
				}
			}
			for _, account := range entry.GetAccounts() {
				pages = append(pages, tui.Page{Title: provider.AccountTitle(entry, account.GetName()), Trail: []string{entry.GetDisplayName()},
					About: entry.GetDisplayName() + " account", Words: account.GetName(), Argument: AccountOf + entry.GetName() + ":" + account.GetName(),
					Keys: []string{key + ".accounts." + account.GetName() + "."}})
			}
		}
		// Connector pages with Keys without an added provider yet are still reachable from Settings search.
		for spec, specPages := range bySpec {
			if seenSpec[spec] {
				continue
			}
			for _, pg := range specPages {
				if len(pg.Keys) > 0 {
					pages = append(pages, tui.Page{Title: pg.Title, About: pg.About, Argument: PageOf + spec + ":" + pg.Title, Keys: pg.Keys})
				}
			}
		}
		return pages
	})
}

// limitPages returns Settings search entries for configured model and provider limits, caching previous results during refresh.
func limitPages(kit *tui.Kit, service providerv1connect.ProviderServiceClient, name string) []tui.Page {
	return kit.Remembered(rememberKey(kit, ModelList, name), func() []tui.Page {
		limits, err := service.Limits(kit.Env.Ctx, &providerv1.LimitsRequest{Profile: name})
		if err != nil {
			return nil
		}
		pages := []tui.Page{}
		for _, limit := range limits.GetLimits() {
			title := limit.GetModel()
			if title == "" {
				title = "All " + limit.GetProviderTitle() + " models"
			}
			pages = append(pages, tui.Page{Title: title, Trail: []string{"Limits and abilities"}, About: limit.GetProviderTitle() + " limits",
				Words: limit.GetProvider() + " " + limit.GetProviderTitle(), Argument: LimitOf + limit.GetProvider() + ":" + limit.GetModel()})
		}
		return pages
	})
}
