package server

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/slash"
)

// Choice kinds supported by Choices.
const (
	// Delegation backends for /delegation.
	ChoiceDelegation = "delegation"
	// Models on the active provider for /model.
	ChoiceModel = "model"
	// Configured profile providers for /model --provider.
	ChoiceProvider = "provider"
	// Accounts on the active provider for /model --account.
	ChoiceAccount = "account"
)

// Choices returns autocomplete values for agent slash commands based on the session (or new-session defaults) and cached model catalogs.
func (a *Agent) Choices(ctx context.Context, cfg *config.Config, sessionID, kind string) []slash.Value {
	var out []slash.Value
	// This resolves the active session route, falling back to new-session defaults.
	route := func() (provider.Instance, provider.Route, error) {
		if r := a.here(sessionID); r != nil {
			return a.currentBy(r, a.viewing(r))
		}
		// Read-only lookup without claiming session ownership.
		if store, err := a.store(); err == nil && sessionID != "" {
			if record, err := store.Get(ctx, sessionID); err == nil {
				r := a.detached(record)
				return a.currentBy(r, a.viewing(r))
			}
		}
		return a.NewChats(cfg)
	}
	switch kind {
	case ChoiceDelegation:
		for _, info := range a.delegation.List(cfg) {
			if info.Available {
				out = append(out, slash.Value{Text: info.Name, About: info.Title})
			}
		}
	case ChoiceModel:
		instance, routed, err := route()
		if err != nil {
			return nil
		}
		for _, id := range a.models.Host().Catalog(ctx, cfg, routed, false).IDs {
			out = append(out, slash.Value{Text: id, About: instance.Label() + " model"})
		}
	case ChoiceProvider:
		for _, instance := range a.providers.Instances(cfg) {
			out = append(out, slash.Value{Text: instance.ID, About: instance.Label()})
		}
	case ChoiceAccount:
		instance, _, err := route()
		if err != nil {
			return nil
		}
		for _, account := range instance.Accounts {
			out = append(out, slash.Value{Text: account, About: instance.Label() + " account"})
		}
	}
	return out
}
