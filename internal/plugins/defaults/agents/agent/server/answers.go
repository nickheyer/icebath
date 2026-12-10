package server

import (
	"cmp"
	"context"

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

// Hold updates a session's provider, model, effort, and speed overrides, clearing all overrides when provider and model are empty.
func (n Answers) Hold(ctx context.Context, session string, to api.Hold) error {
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

// Held returns the session's current model, effort, and speed overrides.
func (n Answers) Held(session *sessionsv1.Session) api.Hold {
	own := sessions.OverridesOf(session)
	if own == nil {
		return api.Hold{}
	}
	text := func(key string) string {
		value, _ := own.Values[key].(string)
		return value
	}
	return api.Hold{Provider: text(agentconfig.Provider), Model: text(agentconfig.Model), Effort: text(agentconfig.ReasoningEffort),
		Speed: text(agentconfig.ServiceTier)}
}

// Steer injects guidance into the session's active reply.
func (n Answers) Steer(ctx context.Context, session, text string) error {
	_, err := n.Agent.SteerMessage(ctx, session, text)
	return err
}
