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

// The agent as programs that reach it over the HTTP API see it: what answers the prompts of the runs they start, takes their guidance,
// and holds a session to the model a program names for it
type Answers struct {
	Agent *Agent
}

// The agent as what answers the prompts of the API's runs
func (a *Agent) Answers() Answers {
	return Answers{Agent: a}
}

// Routes returns nil: Answers does not serve any routes, and the API answers through it.
func (Answers) Routes() []api.Route { return nil }

// Answers the approval prompt of the id with one of the choices it takes
func (n Answers) Approve(_ context.Context, session, id, choice string) error {
	var err error
	if approvals.Canonical(choice) == approvals.Deny {
		_, err = n.Agent.Deny(session, approvals.Answer{ID: id})
	} else {
		_, err = n.Agent.Approve(session, approvals.Answer{ID: id, Choice: choice})
	}
	return err
}

// Answers one question of the set the agent asked
func (n Answers) Answer(ctx context.Context, session, set, question string, values []string) error {
	return Chats{Agent: n.Agent}.Answer(ctx, session, set, question, values)
}

// The provider and the model the agent of the profile answers with while nothing names another, as a program is told them: the provider by
// its name in the profile, and the model as the settings write it, every ${NAME} kept. Both as the settings write them where they name
// nothing that can answer, the provider by its name where the profile has it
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

// Holds the session to the model of the provider, and to the effort and the speed where the hold names them, one it does not name
// being let go of. With neither a provider nor a model the session lets go of all of it
func (n Answers) Hold(ctx context.Context, session string, to api.Hold) error {
	if to.Provider == "" && to.Model == "" {
		to = api.Hold{}
	}
	// An effort or a speed nobody may choose is refused before anything of the session changes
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

// What the session's own settings hold it to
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

// Has the reply the session writes take the guidance into account
func (n Answers) Steer(ctx context.Context, session, text string) error {
	_, err := n.Agent.SteerMessage(ctx, session, text)
	return err
}
