package app

import (
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// Pages inside Providers that a search of Settings finds: the page of each provider of the profile, and over it the page of each of its
// accounts. Listing the providers looks at the credential of every provider and account, which takes time, so they come as last read
// while they are read again; the names the listing gives are kept for the rows of Settings that name a provider of the profile
func providerPages(kit *tui.Kit, service providerv1connect.ProviderServiceClient, kept *names, name string) []tui.Page {
	return tui.Remembered(Screen+":"+name, func() []tui.Page {
		listed, err := service.List(kit.Env.Ctx, &providerv1.ListRequest{Profile: name})
		if err != nil {
			return nil
		}
		kept.keep(name, listed.GetProviders())
		pages := []tui.Page{}
		for _, entry := range listed.GetProviders() {
			key := providerconfig.Key + "." + entry.GetName()
			pages = append(pages, tui.Page{Title: entry.GetDisplayName(), About: entry.GetStanding(), Words: entry.GetName() + " " + entry.GetSpec(),
				Argument: LoginsOf + entry.GetName(), Keys: []string{key + "."}})
			for _, account := range entry.GetAccounts() {
				pages = append(pages, tui.Page{Title: provider.AccountTitle(entry, account.GetName()), Trail: []string{entry.GetDisplayName()},
					About: "An account of " + entry.GetDisplayName(), Words: account.GetName(), Argument: AccountOf + entry.GetName() + ":" + account.GetName(),
					Keys: []string{key + ".accounts." + account.GetName() + "."}})
			}
		}
		return pages
	})
}

// Pages inside Model list that a search of Settings finds: the limits of each model or provider you set. Reading the limits reads the
// families of every model the registry of models knows, which takes time, so they come as last read while they are read again
func limitPages(kit *tui.Kit, service providerv1connect.ProviderServiceClient, name string) []tui.Page {
	return tui.Remembered(ModelList+":"+name, func() []tui.Page {
		limits, err := service.Limits(kit.Env.Ctx, &providerv1.LimitsRequest{Profile: name})
		if err != nil {
			return nil
		}
		pages := []tui.Page{}
		for _, limit := range limits.GetLimits() {
			title := limit.GetModel()
			if title == "" {
				title = "Every model of " + limit.GetProviderTitle()
			}
			pages = append(pages, tui.Page{Title: title, Trail: []string{"Limits and abilities"}, About: "Limits of " + limitName(limit),
				Words: limit.GetProvider() + " " + limit.GetProviderTitle(), Argument: LimitOf + limit.GetProvider() + ":" + limit.GetModel()})
		}
		return pages
	})
}
