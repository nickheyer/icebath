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
// keeps automatic and first reply speed from ever being fast; Speed of the subagents on the model they run on; and each model whose
// provider refused the faster tier for the account in a session open now
func (c checks) speed(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	word := cfg.GetString(agentconfig.ServiceTier)
	tier, err := provider.Tier(word)
	var out []doctor.Finding
	switch {
	case err != nil:
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Speed is set to " + word + ", which is no speed icebath knows, so " +
			"requests go at normal speed", Key: "unknown", Fix: "Pick Normal, Slow, Fast, Ultrafast, Automatic or First reply only for Speed " +
			"in /settings agent."})
	case tier == "":
	case tier == "flex":
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Speed is Slow, which a session takes only when it chooses it itself, so new " +
			"sessions go at normal speed", Key: "slow", Fix: "Type /fast slow in a session that can wait, or set Slow as the speed of a job, a batch, " +
			"the subagents or a helper model, which take it on their own."})
	default:
		asked := tier
		if provider.BoundedTier(tier) {
			asked = "priority"
		}
		if route, err := c.agent.MainRoute(cfg); err == nil && len(provider.TierFields(route.Model, route.Spec, route.BaseURL, asked)) == 0 {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: route.Model + " has no " + provider.TierWord(asked) + " tier on " +
				route.Provider + ", so its requests go at normal speed", Key: "untiered", Fix: "The faster tiers are those of Anthropic's own " +
				"API for Claude, of OpenAI's own for its GPT and o models, of xAI's for Grok 4.6, of Google's Gemini API, of Bedrock and of " +
				"Microsoft Foundry for the models each serves at one. Pick such a model with /model, or set Speed to Normal."})
		}
		if provider.BoundedTier(tier) && cfg.GetDuration(agentconfig.FastWindow) <= 0 {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Fast window is zero, so " + provider.SpeedTitle(word) +
				" speed is never fast", Key: "window", Fix: "Give Fast window a length in /settings agent, or set Speed to Normal."})
		}
	}
	// Speed of the subagents, on the provider and model the subagent settings name, else the main ones
	speed := cfg.GetString(delegationconfig.ServiceTier)
	if model, where, untiered := c.providers.Untiered(cfg, cfg.GetString(delegationconfig.Provider), cfg.GetString(delegationconfig.Model),
		speed); untiered {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Speed of the subagents is " + speed + ", which " + model + " does not have " +
			"on " + where, Detail: "subagents go at normal speed", Key: "subagents",
			Fix: "Set Speed under Subagents in /settings back to As the agent or to Normal, or give subagents a model that has it."})
	}
	for _, s := range c.agent.Slowed(cfg.Profile()) {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "The provider refused the faster tier of " + s.Model + " for the account, " +
			"so a session asks for the usual one", Detail: "asked again at " + s.Until.Local().Format(time.TimeOnly), Key: "refused:" + s.Model,
			Fix: "Ask the provider for fast mode capacity on the account, or set Speed to Normal."})
	}
	if len(out) == 0 && tier != "" {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "The model of new sessions is asked for the faster tier as Speed says"})
	}
	return out, nil
}
