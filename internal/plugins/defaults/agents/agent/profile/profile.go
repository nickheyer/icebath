package profile

import (
	"fmt"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

// What the agent moves of its own as a profile is renamed: the runs of its sessions. Why the profile can't move or go now, a reply being
// written on it. And the letting go of its sessions of the profile before the profile's folder moves or goes
type Agent interface {
	Move(old, renamed string) ([]string, error)
	Holds(profile string) string
	StopProfile(profile string) error
	DeleteProfile(profile string) error
	Pinnable(settings *config.Config, provider string) string
}

// The agent as profiles come and go: it tells the model a profile runs, a fresh profile takes the model of the one it is made from, and
// the runs of a renamed profile's sessions follow it
type registrant struct {
	config *config.Config
	agent  Agent
}

func Register(registry *profile.Registry, cfg *config.Config, agent Agent) {
	registry.Register(registrant{config: cfg, agent: agent})
}

// The agent keeps nothing in a profile's folder or under its name that a deleted profile leaves: its sessions go with the session store's,
// and its runs of them are let go of
func (r registrant) Delete(named string) error {
	return r.agent.DeleteProfile(named)
}

func (r registrant) Move(old, renamed string) ([]string, error) {
	return r.agent.Move(old, renamed)
}

func (r registrant) Holds(named string) string {
	return r.agent.Holds(named)
}

// Lets go of the sessions of the profile this process runs before its folder moves, goes or is written over
func (r registrant) Stop(named string) error {
	return r.agent.StopProfile(named)
}

// The model and provider the profile runs with as its settings write them, every ${NAME} kept: what the list of profiles shows of it
func (registrant) Summarize(cfg *config.Config) profile.Summary {
	return profile.Summary{Model: strings.TrimSpace(cast.ToString(cfg.Written(agentconfig.Model))),
		Provider: strings.TrimSpace(cast.ToString(cfg.Written(agentconfig.Provider)))}
}

// Made sets the requested model on a new profile. When no model was requested, a new profile that lacks its own model and provider,
// clones included, copies them from the launching profile.
func (r registrant) Made(making profile.Making) ([]string, error) {
	target := r.config.In(making.Profile)
	if making.Model != "" && making.Provider != "" {
		if why := r.agent.Pinnable(target, making.Provider); why != "" {
			return nil, profile.Worded(fmt.Sprintf("Model not set: %s.", why))
		}
		if err := target.Set(agentconfig.Provider, making.Provider); err != nil {
			return nil, err
		}
		if err := target.Set(agentconfig.Model, making.Model); err != nil {
			return nil, err
		}
		return []string{fmt.Sprintf("The model is set to %s on %s.", making.Model, making.Provider)}, nil
	}
	if making.Bare || making.Launch == "" {
		return nil, nil
	}
	if target.Stored(agentconfig.Model) != nil && target.Stored(agentconfig.Provider) != nil {
		return nil, nil
	}
	launch := r.config.In(making.Launch)
	model, provider := launch.GetString(agentconfig.Model), launch.GetString(agentconfig.Provider)
	if model == "" || provider == "" {
		return nil, nil
	}
	if err := target.Set(agentconfig.Provider, provider); err != nil {
		return nil, err
	}
	if err := target.Set(agentconfig.Model, model); err != nil {
		return nil, err
	}
	return []string{fmt.Sprintf("The model and provider are taken from the profile %s.", making.Launch)}, nil
}
