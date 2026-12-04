package server

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/slash"
)

// Kinds of values Choices gives
const (
	// Places subagents may run, for /delegation
	ChoiceDelegation = "delegation"
	// Models of the provider the session runs on, for /model
	ChoiceModel = "model"
	// Providers of the profile, for /model --provider
	ChoiceProvider = "provider"
	// Accounts of the provider the session runs on, for /model --account
	ChoiceAccount = "account"
)

// Values a hole of one of the agent's commands takes, as a user completes its line, by the kind asked: places subagents run, the models
// and the accounts of the provider the session runs on, of the model of new sessions where the line names no session, and the providers of the
// profile. Read from what is kept, the catalog of models as last fetched
func (a *Agent) Choices(ctx context.Context, cfg *config.Config, sessionID, kind string) []slash.Value {
	var out []slash.Value
	// The provider and model the session runs on, otherwise those of new sessions
	route := func() (provider.Instance, provider.Route, error) {
		if r := a.here(sessionID); r != nil {
			return a.currentBy(r, a.viewing(r))
		}
		// A session this process does not run is read, never taken, to complete a line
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
			out = append(out, slash.Value{Text: id, About: "a model of " + instance.Label()})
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
			out = append(out, slash.Value{Text: account, About: "an account of " + instance.Label()})
		}
	}
	return out
}
