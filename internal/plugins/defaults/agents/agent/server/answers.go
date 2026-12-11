package server

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/api"
	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Answers exposes agent prompt resolution, steering, and model holds for the HTTP API.
type Answers struct {
	Agent *Agent
}

// Answers returns the Answers adapter for the agent.
func (a *Agent) Answers() Answers {
	return Answers{Agent: a}
}

// Routes returns nil because Answers does not register standalone HTTP routes.
func (Answers) Routes() []api.Route { return nil }

// Approve resolves an approval prompt by ID.
func (n Answers) Approve(_ context.Context, session, id, choice string) error {
	var err error
	if approvals.Canonical(choice) == approvals.Deny {
		_, err = n.Agent.Deny(session, approvals.Answer{ID: id})
	} else {
		_, err = n.Agent.Approve(session, approvals.Answer{ID: id, Choice: choice})
	}
	return err
}

// Answer submits responses to a clarify question set.
func (n Answers) Answer(ctx context.Context, session, set, question string, values []string) error {
	return Chats{Agent: n.Agent}.Answer(ctx, session, set, question, values)
}

// Main returns the profile's default provider ID and model string, falling back to unexpanded config text if unroutable.
func (n Answers) Main(cfg *config.Config) (string, string) {
	name, model := cfg.GetString(agentconfig.Provider), cfg.GetString(agentconfig.Model)
	if instance, route, err := n.Agent.routeModel(cfg, "", name, model); err == nil {
		return instance.ID, shownModel(cfg, instance, agentconfig.Model, cmp.Or(route.Model, model))
	}
	named := writtenText(cfg, agentconfig.Provider)
	if instance, ok := n.Agent.providers.Instance(cfg, name); ok {
		named = instance.ID
	}
	return named, writtenText(cfg, agentconfig.Model)
}

// Mixtures returns the enabled mixture presets by name and the preset every reply uses, or "" when replies use the session model.
// Only presets written in the settings count.
func (n Answers) Mixtures(cfg *config.Config) ([]string, string) {
	var enabled []string
	for _, name := range agentconfig.MixtureNames(cfg) {
		if m, ok := mixtureNamed(cfg, name); ok && m.enabled {
			enabled = append(enabled, m.name)
		}
	}
	active := mixtureSet(cfg)
	if !slices.Contains(enabled, active) {
		active = ""
	}
	return enabled, active
}

// mixturePick returns the enabled mixture preset named name, or an error that names the presets that can be picked.
func mixturePick(settings *config.Config, name string) (string, error) {
	if m, ok := mixtureNamed(settings, strings.TrimSpace(name)); ok && m.enabled {
		return m.name, nil
	}
	var enabled []string
	for _, each := range agentconfig.MixtureNames(settings) {
		if m, ok := mixtureNamed(settings, each); ok && m.enabled {
			enabled = append(enabled, m.name)
		}
	}
	if len(enabled) == 0 {
		return "", fmt.Errorf("There is no mixture named %s, and no mixture is turned on. Add one in /settings mixtures.", name)
	}
	return "", fmt.Errorf("There is no enabled mixture named %s. Pick one of: %s.", name, strings.Join(enabled, ", "))
}

// Hold updates a session's provider, model, effort, and speed overrides, clearing all overrides when provider and model are empty.
// The mixture provider locks the session to the named mixture preset instead of a model.
func (n Answers) Hold(ctx context.Context, session string, to api.Hold) error {
	if to.Provider == api.MixtureProvider {
		r, err := n.Agent.run(session)
		if err != nil {
			return err
		}
		preset, err := mixturePick(n.Agent.settings(r), to.Model)
		if err != nil {
			return err
		}
		_, err = n.Agent.SetMixture(ctx, session, preset, false)
		return err
	}
	// A model lock, and clearing the lock, both release a mixture the session was locked to.
	if own := n.heldMixture(ctx, session); own != "" {
		if _, err := n.Agent.SetMixture(ctx, session, "", true); err != nil {
			return err
		}
	}
	if to.Provider == "" && to.Model == "" {
		to = api.Hold{}
	}
	// Reject invalid effort or speed before mutating session state.
	if to.Effort != "" {
		if _, err := effortValue(to.Effort); err != nil {
			return err
		}
	}
	if to.Speed != "" {
		if _, err := speedValue(to.Speed); err != nil {
			return err
		}
	}
	if _, err := n.Agent.SetModel(ctx, session, to.Provider, to.Model, to == api.Hold{}); err != nil {
		return err
	}
	if _, err := n.Agent.SetEffort(ctx, session, to.Effort, to.Effort == ""); err != nil {
		return err
	}
	_, err := n.Agent.SetSpeed(ctx, session, to.Speed, to.Speed == "")
	return err
}

// heldMixture returns the mixture preset session id is locked to, or "" when it is locked to none.
func (n Answers) heldMixture(ctx context.Context, id string) string {
	store, err := n.Agent.store()
	if err != nil {
		return ""
	}
	session, err := store.Get(ctx, id)
	if err != nil {
		return ""
	}
	own := sessions.OverridesOf(session)
	if own == nil {
		return ""
	}
	preset, _ := own.Values[agentconfig.MixtureActive].(string)
	return preset
}

// Held returns the session's current model, effort, and speed overrides. A session locked to a mixture preset reports the mixture
// provider with the preset as its model.
func (n Answers) Held(session *sessionsv1.Session) api.Hold {
	own := sessions.OverridesOf(session)
	if own == nil {
		return api.Hold{}
	}
	text := func(key string) string {
		value, _ := own.Values[key].(string)
		return value
	}
	if preset := text(agentconfig.MixtureActive); preset != "" {
		return api.Hold{Provider: api.MixtureProvider, Model: preset}
	}
	return api.Hold{Provider: text(agentconfig.Provider), Model: text(agentconfig.Model), Effort: text(agentconfig.ReasoningEffort),
		Speed: text(agentconfig.ServiceTier)}
}

// Steer injects guidance into the session's active reply.
func (n Answers) Steer(ctx context.Context, session, text string) error {
	_, err := n.Agent.SteerMessage(ctx, session, text)
	return err
}
