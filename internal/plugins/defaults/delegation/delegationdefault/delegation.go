package delegationdefault

import (
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/delegation"
	delegationconfig "github.com/lotekrelay/icebath/v2/internal/delegation/config"
)

// backend routes subagents using delegation settings, falling back to the caller's model.
type backend struct{}

func registerDelegation(registry *delegation.Registry) {
	registry.Register(backend{})
}

func (backend) Backends() []delegation.Backend {
	return []delegation.Backend{{
		Name:    delegation.Default,
		Title:   "Built-in",
		Summary: "Run subagents using delegation settings, or fall back to the caller's model",
		Route:   route,
	}}
}

// route builds the delegation route from config.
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
