package profile

import (
	"fmt"
	"strings"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

// Agent defines profile lifecycle operations required by the profile registrant.
type Agent interface {
	Move(old, renamed string) ([]string, error)
	Holds(profile string) string
	Pending(profile string) string
	StopProfile(profile string) error
	DeleteProfile(profile string) error
	Pinnable(settings *config.Config, provider string) string
}

// Integrates agent lifecycle and model inheritance with profile management.
type registrant struct {
	config *config.Config
	agent  Agent
}

func Register(registry *profile.Registry, cfg *config.Config, agent Agent) {
	registry.Register(registrant{config: cfg, agent: agent})
}

// Delete stops active runs and cleans up agent state for the deleted profile.
func (r registrant) Delete(named string) error {
	return r.agent.DeleteProfile(named)
}

func (r registrant) Move(old, renamed string) ([]string, error) {
	return r.agent.Move(old, renamed)
}

func (r registrant) Holds(named string) string {
	return r.agent.Holds(named)
}

// Pending names the agent work of the profile that starts a turn later, such as a background delegation, so a restart or a suspend
// waits for it.
func (r registrant) Pending(named string) string {
	return r.agent.Pending(named)
}

// Stop halts active sessions for the profile before its directory is moved, deleted, or overwritten.
func (r registrant) Stop(named string) error {
	return r.agent.StopProfile(named)
}

// Summarize returns the configured model and provider without expanding environment variables.
func (registrant) Summarize(cfg *config.Config) profile.Summary {
	return profile.Summary{Model: strings.TrimSpace(cast.ToString(cfg.Written(agentconfig.Model))),
		Provider: strings.TrimSpace(cast.ToString(cfg.Written(agentconfig.Provider)))}
}

// Made sets the requested model on a new profile, or copies model and provider from the launching profile when missing.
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
		return []string{fmt.Sprintf("Model set to %s on %s.", making.Model, making.Provider)}, nil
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
	return []string{fmt.Sprintf("Model and provider copied from profile %s.", making.Launch)}, nil
}
