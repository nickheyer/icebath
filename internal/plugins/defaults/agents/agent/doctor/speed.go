package doctor

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	delegationconfig "github.com/nickheyer/icebath/v2/internal/delegation/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Whether the speed new sessions ask for can be had: a word that names no speed, a speed on a model whose provider has no such tier for it,
// which sends every request at normal speed, Slow, which the profile's sessions never take on its word alone, a Fast window of zero, which
// keeps automatic and first reply speed from ever being fast. Speed of the subagents on the model they run on. And each model whose
// provider refused the faster tier for the account in a session open now
func (c checks) speed(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	word := cfg.GetString(agentconfig.ServiceTier)
	tier, err := provider.Tier(word)
	var out []doctor.Finding
	switch {
	case err != nil:
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Speed is set to " + word + ", which is unrecognized. Requests use normal speed", Key: "unknown", Fix: "Choose Normal, Slow, Fast, Ultrafast, Automatic or First reply only in /settings agent."})
	case tier == "":
	case tier == "flex":
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Slow speed requires an explicit session choice. New sessions use normal speed", Key: "slow", Fix: "Use /fast slow in a session, or select Slow for a job, batch, subagent or helper model."})
	default:
		asked := tier
		if provider.BoundedTier(tier) {
			asked = "priority"
		}
		if route, err := c.agent.MainRoute(cfg); err == nil && len(provider.TierFields(c.catalog.Host().Facts(ctx, cfg, route), route.Mode, asked)) == 0 {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: route.Model + " has no " + provider.TierWord(asked) + " tier on " +
				route.Provider + ", so requests use normal speed", Key: "untiered", Fix: "Choose a model and provider that support faster tiers with /model, or set Speed to Normal."})
		}
		if provider.BoundedTier(tier) && cfg.GetDuration(agentconfig.FastWindow) <= 0 {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Fast window is zero, so " + provider.SpeedTitle(word) +
				" speed never activates", Key: "window", Fix: "Set a positive Fast window in /settings agent, or set Speed to Normal."})
		}
	}
	// Speed of the subagents, on the provider and model the subagent settings name, otherwise the main ones
	speed := cfg.GetString(delegationconfig.ServiceTier)
	if model, where, untiered := c.providers.Untiered(ctx, cfg, c.catalog.Host(), cfg.GetString(delegationconfig.Provider),
		cfg.GetString(delegationconfig.Model), speed); untiered {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Subagent speed is " + speed + ", which " + model + " does not have " +
			"on " + where, Detail: "Subagents use normal speed", Key: "subagents",
			Fix: "Set subagent Speed to inherit from the agent or use Normal, or choose a model that supports this speed."})
	}
	for _, s := range c.agent.Slowed(cfg.Profile()) {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "The provider rejected the faster tier for " + s.Model + " on this account. Sessions use the normal tier", Detail: "Next retry: " + s.Until.Local().Format(time.TimeOnly), Key: "refused:" + s.Model,
			Fix: "Request fast mode capacity from the provider, or set Speed to Normal."})
	}
	if len(out) == 0 && tier != "" {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "New sessions request the configured faster tier"})
	}
	return out, nil
}
