package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Precedence sources for a session's reasoning effort, from highest to lowest.
const (
	// Explicit effort from a subagent route, settings, or parent inheritance.
	effortSubagent = "subagent"
	// Per-turn override requested by an automated run.
	effortRun = "run"
	// Session-level override set via /reasoning or This session.
	effortChat = "chat"
	// Per-model override under Reasoning by model.
	effortModel = "model"
	// Default reasoning effort setting configured on the profile.
	effortProfile = "profile"
)

// effortOf returns the active reasoning effort and its source. When turn is true, it includes per-run overrides and the active model.
func (a *Agent) effortOf(r *run, turn bool) (string, string) {
	r.mu.Lock()
	own, w := r.effort, r.wants
	r.mu.Unlock()
	if own != "" {
		return own, effortSubagent
	}
	if !turn {
		w = nil
	}
	settings := a.settingsWith(r, w)
	if w != nil {
		if _, asked := w.settings[agentconfig.ReasoningEffort]; asked {
			if effort := settings.GetString(agentconfig.ReasoningEffort); effort != "" {
				return effort, effortRun
			}
		}
	}
	if _, held := r.own()[agentconfig.ReasoningEffort]; held {
		if effort := a.ownSettings(r).GetString(agentconfig.ReasoningEffort); effort != "" {
			return effort, effortChat
		}
	}
	model := a.effortModel(r, turn)
	if effort, ok := a.providers.Overridden(settings, model); ok {
		return effort, effortModel
	}
	if effort := settings.GetString(agentconfig.ReasoningEffort); effort != "" {
		return effort, effortProfile
	}
	return "", ""
}

// effortModel returns the model used for effort resolution (active model if turn is true, configured model otherwise) without refreshing
// accounts.
func (a *Agent) effortModel(r *run, turn bool) string {
	if turn {
		_, route, _ := a.currentBy(r, a.viewing(r))
		return route.Model
	}
	_, route, _ := a.routeBy(r, a.ownSettings(r), a.viewing(r))
	return route.Model
}

// inheritedEffort resolves a subagent's fallback effort from per-model overrides for model or the parent session's own effort.
func (a *Agent) inheritedEffort(parent *run, model string) string {
	if effort, ok := a.providers.Overridden(a.ownSettings(parent), model); ok && model != "" {
		return effort
	}
	return a.ownEffort(parent)
}

// effortSaid returns a human-readable description of where the active reasoning effort comes from.
func (a *Agent) effortSaid(r *run) string {
	switch _, from := a.effortOf(r, false); from {
	case effortSubagent:
		return "set for this subagent"
	case effortRun:
		return "set for this run"
	case effortChat:
		return "set for this session"
	case effortModel:
		return "set for this model under Reasoning by model"
	case effortProfile:
		return "from the profile's Reasoning effort setting"
	}
	return "default"
}

// modelEffort returns the per-model reasoning effort override for the session's configured model, or empty if unset.
func (a *Agent) modelEffort(r *run) string {
	effort, _ := a.providers.Overridden(a.ownSettings(r), a.effortModel(r, false))
	return effort
}

// levelValue validates that effort is a recognized reasoning effort level.
func levelValue(effort string) (string, error) {
	effort = strings.ToLower(strings.TrimSpace(effort))
	if !slices.Contains(provider.Ladder, effort) {
		return "", fmt.Errorf("A model's reasoning effort must be %s.", strs.Or(provider.Ladder))
	}
	return effort, nil
}

// SetModelEffort sets or clears the per-model reasoning effort override in the profile config and returns a status message.
func (a *Agent) SetModelEffort(ctx context.Context, id, effort string, clear bool) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	model := a.effortModel(r, false)
	if model == "" {
		return "", errors.New("This session does not have a model yet, so its reasoning effort cannot be set. Pick a model with /model.")
	}
	var value string
	if !clear {
		if value, err = levelValue(effort); err != nil {
			return "", err
		}
	}
	settings := a.config.In(r.profileName())
	held, _ := settings.Get(agentconfig.ReasoningOverrides).(map[string]any)
	table, order := maps.Clone(held), settings.Order(agentconfig.ReasoningOverrides)
	if clear {
		removed := 0
		for {
			key, _, ok := provider.OverriddenBy(model, table, order)
			if !ok {
				break
			}
			if err := settings.SetNamed(agentconfig.ReasoningOverrides, nil, key); err != nil {
				return "", err
			}
			delete(table, key)
			removed++
		}
		if removed == 0 {
			return model + " does not have a per-model reasoning effort, so it uses the Reasoning effort setting.", nil
		}
		return model + " uses the Reasoning effort setting again, in every session for the profile.", nil
	}
	key := model
	if found, _, ok := provider.OverriddenBy(model, table, order); ok {
		key = found
	}
	if err := settings.SetNamed(agentconfig.ReasoningOverrides, value, key); err != nil {
		return "", err
	}
	said := "Reasoning effort for " + model + " is set to " + effortWords(value) + " in every session for the profile."
	if _, from := a.effortOf(r, false); from == effortChat || from == effortSubagent {
		said += " This session has its own override (" + a.shownEffort(r) + "). Run /reasoning reset to use the model setting."
	}
	return said, nil
}
