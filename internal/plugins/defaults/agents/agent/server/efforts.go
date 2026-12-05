package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Where the effort a session's model thinks with comes from, first to last as one wins over the next
const (
	// A subagent's own: the effort of its route, the one subagents are set to, or what it took of the session that delegated
	effortSubagent = "subagent"
	// What a run asks of its turn in a session it did not make
	effortRun = "run"
	// The session's own, set with /reasoning or a row of This session
	effortChat = "chat"
	// Reasoning by model, for the model the session's next call takes
	effortModel = "model"
	// Reasoning effort of the profile
	effortProfile = "profile"
)

// Effort the session's model thinks with, and where it comes from: a subagent's own, a run's own for its turn, the session's own, the
// effort Reasoning by model gives the model the next call takes (a fallback's, a mixture's acting model's), the profile's Reasoning
// effort. Empty for the model's own default. For the turn running, what a run asks of it counts and the model is the one the call takes;
// otherwise the session's own settings and model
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

// Model the effort of the session is for: the one the next call takes for the turn running, otherwise the one its own settings give; its
// account read as it is kept, never renewed for this
func (a *Agent) effortModel(r *run, turn bool) string {
	if turn {
		_, route, _ := a.currentBy(r, a.viewing(r))
		return route.Model
	}
	_, route, _ := a.routeBy(r, a.ownSettings(r), a.viewing(r))
	return route.Model
}

// inheritedEffort returns a subagent's effort when neither its route nor the subagent settings set an effort: the Reasoning by model
// effort for the subagent's model, otherwise the delegating session's effort. It never uses the voice mode effort, a mixture's effort or a
// run's effort for the running turn.
func (a *Agent) inheritedEffort(parent *run, model string) string {
	if effort, ok := a.providers.Overridden(a.ownSettings(parent), model); ok && model != "" {
		return effort
	}
	return a.ownEffort(parent)
}

// Where the effort of the session comes from, in words after the effort, such as "for this model, as Reasoning by model sets it"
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

// Effort Reasoning by model gives the model the session runs on, empty for none
func (a *Agent) modelEffort(r *run) string {
	effort, _ := a.providers.Overridden(a.ownSettings(r), a.effortModel(r, false))
	return effort
}

// The effort of a model as Reasoning by model keeps it, refused when it is none of the ladder
func levelValue(effort string) (string, error) {
	effort = strings.ToLower(strings.TrimSpace(effort))
	if !slices.Contains(provider.Ladder, effort) {
		return "", fmt.Errorf("A model's reasoning effort must be %s.", strs.Or(provider.Ladder))
	}
	return effort, nil
}

// Sets how hard the model the session runs on thinks in every session of the profile, as Reasoning by model keeps it, in the entry that
// names the model already whatever spelling it writes, otherwise under the model's id. With clear the model thinks as Reasoning effort says
// again, every entry that names it let go of. The note the control gives
func (a *Agent) SetModelEffort(ctx context.Context, id, effort string, clear bool) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	model := a.effortModel(r, false)
	if model == "" {
		return "", errors.New("This session has no model yet, so its reasoning effort can't be set. Pick a model with /model.")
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
			return model + " has no per-model reasoning effort, so it uses the Reasoning effort setting.", nil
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
	said := "Reasoning effort for " + model + " is now " + effortWords(value) + " in every session for the profile."
	if _, from := a.effortOf(r, false); from == effortChat || from == effortSubagent {
		said += " This session keeps its own, " + a.shownEffort(r) + ": /reasoning reset lets the model's take over."
	}
	return said, nil
}
