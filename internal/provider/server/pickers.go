package server

import (
	"cmp"
	"context"
	"slices"
	"strings"

	auxiliaryconfig "github.com/lotekrelay/icebath/v2/internal/auxiliary/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	providerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1"
)

// Pickers lists the models and the providers of a profile for settings that pick one. A model or an account setting beside a provider
// setting sets that provider setting with it.
func (s *service) Pickers() []config.Picker {
	return []config.Picker{
		{Kind: providerconfig.PickModel, Custom: true, Search: true, Choices: s.pickModels, Beside: besideProvider},
		{Kind: providerconfig.PickProvider, Search: true, Choices: s.pickProviders},
		{Kind: providerconfig.PickAccount, Search: true, Choices: s.pickAccounts, Beside: besideProvider},
		{Kind: auxiliaryconfig.PickEffort, Sole: true, Choices: s.pickEfforts},
	}
}

// besideProvider returns the provider setting a model or account setting at key is set together with, or nothing for a setting inside
// a provider's own section or one with no provider setting beside it.
func besideProvider(key string) []string {
	if beside := providerconfig.Beside(key); beside != "" {
		return []string{beside}
	}
	return nil
}

// pickAccounts lists the accounts of the provider an account setting belongs to, each with its state, after the ways of choosing
// among them that the setting declares. Rotation is listed as unavailable while no account is enabled for it.
func (s *service) pickAccounts(ctx context.Context, cfg *config.Config, asked config.PickerQuery) (config.PickerResult, error) {
	var result config.PickerResult
	owner := providerconfig.Owner(asked.Key)
	if beside := providerconfig.Beside(asked.Key); owner == "" && beside != "" {
		owner = strings.TrimSpace(cfg.GetString(beside))
	}
	if owner == "" {
		result.Note = "Select a provider first, then choose an account."
		return result, nil
	}
	listed, err := s.List(ctx, &providerv1.ListRequest{Profile: cfg.Profile()})
	if err != nil {
		return result, err
	}
	at := slices.IndexFunc(listed.GetProviders(), func(entry *providerv1.Provider) bool { return entry.GetName() == owner })
	if at < 0 {
		result.Note = "Provider " + owner + " was not found in this profile."
		return result, nil
	}
	entry := listed.GetProviders()[at]
	if len(entry.GetAccounts()) == 0 {
		result.Note = "No accounts for " + entry.GetDisplayName() + " yet. Add an account to the provider first."
		return result, nil
	}
	if !slices.ContainsFunc(entry.GetAccounts(), (*providerv1.Account).GetRotate) {
		result.Options = append(result.Options, config.PickerOption{Value: providerconfig.Rotation, Title: "Rotation",
			About: "No account is enabled for rotation", Unavailable: true})
	}
	for _, account := range entry.GetAccounts() {
		result.Options = append(result.Options, config.PickerOption{Value: account.GetName(), Title: cmp.Or(account.GetTitle(), account.GetName()),
			About: account.GetState(), Group: "Accounts"})
	}
	return result, nil
}

// pickEfforts lists the reasoning efforts of the model a reasoning effort setting governs. That is the model the settings beside it
// name, and when they name none, the provider and model new sessions start on. A model whose efforts are unknown offers every
// effort, one that cannot reason offers none, and one that always reasons does not offer to answer without thinking.
func (s *service) pickEfforts(ctx context.Context, cfg *config.Config, asked config.PickerQuery) (config.PickerResult, error) {
	var result config.PickerResult
	prefix := asked.Key[:strings.LastIndex(asked.Key, ".")+1]
	name, model := "", ""
	if prefix != "" {
		name = strings.TrimSpace(cfg.GetString(prefix + providerconfig.PickProvider))
		model = strings.TrimSpace(cfg.GetString(prefix + providerconfig.PickModel))
	}
	if name == auxiliaryconfig.Auto || name == auxiliaryconfig.Main {
		name = ""
	}
	if providerKey, modelKey, ok := s.providers.Primary(); ok && name == "" && model == "" &&
		prefix != modelKey[:strings.LastIndex(modelKey, ".")+1] {
		name, model = strings.TrimSpace(cfg.GetString(providerKey)), strings.TrimSpace(cfg.GetString(modelKey))
	}
	offered, reasons, always := provider.Efforts, true, false
	if detail := s.modelDetail(ctx, cfg.Profile(), name, model); detail != nil {
		reasons, always = detail.Reasoning == nil || detail.GetReasoning(), detail.GetMandatoryReasoning()
		if len(detail.GetEfforts()) > 0 {
			offered = detail.GetEfforts()
		}
	}
	if !reasons {
		result.Note = "This model does not support reasoning effort."
		return result, nil
	}
	for _, effort := range offered {
		if effort != "none" {
			result.Options = append(result.Options, config.PickerOption{Value: effort, Title: provider.EffortTitle(effort)})
		}
	}
	if !always {
		result.Options = append(result.Options, config.PickerOption{Value: "none", Title: provider.EffortTitle("none"),
			About: "Answers without thinking first"})
	}
	return result, nil
}

// modelDetail reads what the named provider lists about model, taking the first ready provider when name is empty and the
// provider's default model when model is empty. It returns nil when the provider or the model is not found.
func (s *service) modelDetail(ctx context.Context, profile, name, model string) *providerv1.Model {
	listed, err := s.List(ctx, &providerv1.ListRequest{Profile: profile})
	if err != nil {
		return nil
	}
	var entry *providerv1.Provider
	for _, each := range listed.GetProviders() {
		if each.GetName() == name || name == "" && entry == nil && each.GetReady() {
			entry = each
		}
	}
	if entry == nil {
		return nil
	}
	model = cmp.Or(model, entry.GetDefaultModel())
	read, err := s.Models(ctx, &providerv1.ModelsRequest{Provider: entry.GetName(), Profile: profile})
	if err != nil {
		return nil
	}
	for _, detail := range read.GetDetails() {
		if detail.GetId() == model {
			return detail
		}
	}
	return nil
}

// pickModels lists the models of each provider the question allows, from the kept model list of the provider and the models its
// settings name. A setting inside a provider's own section lists that provider alone, a model setting beside a provider setting
// follows the provider chosen there, and a list outside any provider pairs each model with its provider.
func (s *service) pickModels(ctx context.Context, cfg *config.Config, asked config.PickerQuery) (config.PickerResult, error) {
	var result config.PickerResult
	allowed := providerconfig.Of(strings.ToLower(asked.Param))
	owner, beside := providerconfig.Owner(asked.Key), providerconfig.Beside(asked.Key)
	if owner == "" && beside != "" {
		if chosen := strings.TrimSpace(cfg.GetString(beside)); chosen != "" {
			if _, known := s.providers.Instance(cfg, chosen); known {
				owner = chosen
			}
		}
	}
	paired := owner == "" && asked.Setting.Kind() == config.List
	look, wired := s.credentials.Look(), s.transports.Factories()
	var stale []provider.Route
	for _, instance := range s.providers.Every(cfg) {
		if owner != "" && instance.ID != owner {
			continue
		}
		if len(allowed) > 0 && !slices.Contains(allowed, strings.ToLower(instance.Spec.Name)) &&
			!slices.Contains(allowed, strings.ToLower(instance.ID)) {
			continue
		}
		standard := s.models.DefaultModel(cfg, instance)
		seen := map[string]bool{}
		add := func(id, title, about string) {
			if id = strings.TrimSpace(id); id == "" || id == providerconfig.NoModels || seen[id] {
				return
			}
			seen[id] = true
			value, badge := id, ""
			if paired {
				value = providerconfig.Pair(instance.ID, id)
			}
			switch {
			case instance.Disabled:
				badge = "Off"
			case id == standard:
				badge = "Default"
			}
			option := config.PickerOption{
				Value:       value,
				Title:       cmp.Or(strings.TrimSpace(title), id),
				About:       cmp.Or(strings.TrimSpace(about), instance.Label()),
				Group:       instance.Label(),
				Badge:       badge,
				Unavailable: instance.Disabled,
			}
			// A model of a setting beside a provider setting belongs to its provider, which the provider setting takes with it.
			if beside != "" && !paired {
				option.Sets = map[string]any{beside: instance.ID}
			}
			result.Options = append(result.Options, option)
		}
		viewed, unready := look.View(instance, "", "", wired)
		if route := viewed.Route; route.Spec != "" {
			catalog, kept := s.models.CachedCatalog(cfg, route)
			if !kept && unready == nil && !models.IsOffline(ctx) {
				stale = append(stale, route)
			}
			for _, row := range catalog.Rows {
				add(row.Facts.ID, row.Facts.Title, cmp.Or(row.Note, row.Facts.About))
			}
			if len(catalog.Rows) == 0 {
				for _, row := range s.models.Registered(cfg, route, false) {
					if !row.Hidden && row.Chat() {
						add(row.ID, row.Title, row.About)
					}
				}
			}
		}
		for _, id := range slices.Concat(instance.Models, instance.Listed, []string{standard}) {
			add(id, "", "")
		}
	}
	// A provider with no kept list is read in the background, so the next question lists it.
	s.models.Warm(ctx, cfg, stale)
	return result, nil
}

// pickProviders lists the providers of a profile with whether each is ready to use.
func (s *service) pickProviders(_ context.Context, cfg *config.Config, _ config.PickerQuery) (config.PickerResult, error) {
	var result config.PickerResult
	look, wired := s.credentials.Look(), s.transports.Factories()
	for _, instance := range s.providers.Every(cfg) {
		about, badge := instance.Spec.Description, "Ready"
		if _, unready := look.View(instance, "", "", wired); instance.Disabled {
			about, badge = cmp.Or(about, "Disabled provider"), "Off"
		} else if unready != nil {
			about, badge = cmp.Or(about, unready.Error()), "Needs setup"
		}
		result.Options = append(result.Options, config.PickerOption{
			Value:       instance.ID,
			Title:       instance.Label(),
			About:       about,
			Group:       "Providers",
			Badge:       badge,
			Unavailable: instance.Disabled,
		})
	}
	return result, nil
}
