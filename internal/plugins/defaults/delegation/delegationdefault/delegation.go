package delegationdefault

import (
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/delegation"
	delegationconfig "github.com/nickheyer/icebath/v2/internal/delegation/config"
)

// The default strategy: every task runs where the delegation settings say, otherwise where the agent that delegated runs
type backend struct{}

func registerDelegation(registry *delegation.Registry) {
	registry.Register(backend{})
}

func (backend) Backends() []delegation.Backend {
	return []delegation.Backend{{
		Name:    delegation.Default,
		Title:   "Built-in",
		Summary: "Run subagents on the subagent settings, otherwise on the agent's model",
		Route:   route,
	}}
}

// route returns the route every task takes from the subagent settings.
func route(cfg *config.Config, _ delegation.Task) (delegation.Route, error) {
	text := func(key string) string { return strings.TrimSpace(cfg.GetString(key)) }
	r := delegation.Route{
		Model:           text(delegationconfig.Model),
		Provider:        text(delegationconfig.Provider),
		ReasoningEffort: text(delegationconfig.ReasoningEffort),
		Speed:           text(delegationconfig.ServiceTier),
		Fallbacks:       delegationconfig.SubagentFallbacks(cfg),
	}
	if overrides, ok := cfg.Get(delegationconfig.RequestOverrides).(map[string]any); ok && len(overrides) > 0 {
		r.RequestOverrides = overrides
	}
	return r, nil
}
