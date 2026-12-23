package doctor

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/models"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/server"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	agent     *server.Agent
	providers *provider.Registry
	catalog   *models.Registry
}

// Register adds diagnostic checks for agent models, fallbacks, speed, and attachments.
func Register(registry *doctor.Registry, agent *server.Agent, providers *provider.Registry, host *terminal.Terminal, catalog *models.Registry) {
	registry.Register(checks{agent: agent, providers: providers, catalog: catalog})
	registry.Register(attaching{terminal: host})
}

// delisted returns a finding if the provider catalog marks route deprecated or omits it.
func (c checks) delisted(ctx context.Context, cfg *config.Config, route provider.Route, what string) *doctor.Finding {
	rows, ok := c.catalog.Host().Listing(ctx, cfg, route, false)
	if !ok {
		return nil
	}
	shown := route.Provider
	if instance, ok := c.providers.Instance(cfg, route.Provider); ok {
		shown = instance.Label()
	}
	row, listed := models.Find(rows, route.Model)
	switch {
	case !listed:
		return &doctor.Finding{Status: doctor.Note, Text: what + " " + route.Model + " is not listed by " + shown,
			Key: "unlisted:" + route.Model, Fix: "Check the model id, or choose a listed model with /model."}
	case row.Deprecated:
		return &doctor.Finding{Status: doctor.Warn, Text: what + " " + route.Model + " is marked deprecated by " + shown,
			Key: "deprecated:" + route.Model, Fix: "Choose another model with /model."}
	}
	return nil
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "agent.model", Title: "Model in use", Area: doctor.AreaModels, Order: 20, Run: c.model},
		{Name: "agent.model.answer", Title: "Model in use answers", Area: doctor.AreaModels, Order: 21, Reach: doctor.Live, Run: c.answer},
		{Name: "agent.fallbacks", Title: "Fallback models", Area: doctor.AreaModels, Order: 30, Run: c.fallbacks},
		{Name: "agent.fallbacks.answer", Title: "Fallback models answer", Area: doctor.AreaModels, Order: 31, Reach: doctor.Live,
			Limit: 2 * time.Minute, Run: c.chainAnswers},
		{Name: "agent.recovery", Title: "Providers that keep failing", Area: doctor.AreaModels, Order: 32, Run: recovery},
		{Name: "agent.efforts", Title: "Reasoning by model", Area: doctor.AreaModels, Order: 25, Run: efforts},
		{Name: "agent.speed", Title: "Speed", Area: doctor.AreaModels, Order: 26, Run: c.speed},
		{Name: "agent.silent", Title: "Silent reply retries", Area: doctor.AreaModels, Order: 33, Run: silent},
	}
}

// recovery checks whether recovery waits or fallback models protect replies against provider failures.
func recovery(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	tries := cfg.GetInt(agentconfig.RecoveryTries)
	switch chain := len(cfg.GetStringSlice(agentconfig.Fallbacks)); {
	case tries <= 0 && chain == 0:
		return []doctor.Finding{{Status: doctor.Note, Text: "Replies fail immediately once provider retries are exhausted", Key: "unguarded",
			Fix: "Set Recovery tries in /settings so the agent waits and tries again, or add fallback models with /model."}}, nil
	case tries <= 0:
		return []doctor.Finding{{Status: doctor.Note, Text: "Replies fail once all fallback models fail, with no recovery waits", Key: "off",
			Fix: "Set Recovery tries in /settings so the agent waits and tries again."}}, nil
	}
	detail := strs.Count(tries, "wait")
	if total := cfg.GetDuration(agentconfig.RecoveryWait); total > 0 {
		detail += ", " + strs.Span(total) + " in all"
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Recovery waits are enabled after retries and fallbacks fail", Detail: detail}}, nil
}

// model checks whether the default model for new sessions has a valid provider and credentials.
func (c checks) model(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	route, err := c.agent.MainRoute(cfg)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "New sessions have no configured model with valid credentials", Detail: doctor.Said(err),
			Fix: "Choose a model with /model, or set up its provider in /providers.", Key: "unrouted"}}, nil
	}
	if gone := c.delisted(ctx, cfg, route, "The model in use"); gone != nil {
		return []doctor.Finding{*gone}, nil
	}
	shown := route.Provider
	if instance, ok := c.providers.Instance(cfg, route.Provider); ok {
		shown = instance.Label()
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "New sessions use " + route.Model, Detail: shown}}, nil
}

// answer tests whether the default model responds to a live ping.
func (c checks) answer(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	route, err := c.agent.MainRoute(cfg)
	if err != nil {
		return nil, nil
	}
	took, err := c.agent.Ping(ctx, cfg, route)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: route.Model + " did not respond", Detail: doctor.Said(err), Key: "silent",
			Fix: "Check " + route.Provider + "'s key and credit in /providers, or choose another model with /model."}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: route.Model + " responded", Detail: "first words in " + strs.Span(took.Round(10*time.Millisecond))}}, nil
}

// fallbacks validates every configured fallback model and offers a repair to remove invalid entries.
func (c checks) fallbacks(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	chain := c.agent.Fallbacks(cfg)
	var out []doctor.Finding
	routed := 0
	for i, item := range chain {
		if item.Err == nil {
			if gone := c.delisted(ctx, cfg, item.Route, fmt.Sprintf("Fallback %d,", i+1)); gone != nil {
				out = append(out, *gone)
			}
			routed++
			continue
		}
		entry := item.Entry
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: fmt.Sprintf("Fallback %d (%s) is skipped because its route is invalid", i+1, entry),
			Detail: doctor.Said(item.Err), Key: "unrouted:" + entry,
			Fix: "Fix " + entry + " in /model, configure its provider in /providers, or remove it.",
			Repair: func(context.Context) (string, error) {
				return "Removed " + entry + " from fallback models", drop(cfg, entry)
			}})
	}
	if routed > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Count(routed, "fallback model") + " ready to take over if the primary model fails"})
	}
	return out, nil
}

// drop removes entry from the fallback list. An element that reads its models from a variable stays as written, since what the
// variable holds today is not the user's text: when entry comes from one, drop says which variable to change.
func drop(cfg *config.Config, entry string) error {
	kept := []any{}
	var held []string
	for _, item := range cfg.Items(agentconfig.Fallbacks) {
		switch {
		case !slices.Contains(item.Used, entry):
			kept = append(kept, item.Raw)
		case config.Referencing(item.Written):
			kept, held = append(kept, item.Raw), append(held, strings.TrimSpace(item.Written))
		}
	}
	if err := cfg.Set(agentconfig.Fallbacks, kept); err != nil {
		return err
	}
	if len(held) > 0 {
		return fmt.Errorf("%s comes from %s in %s, which stays as written. Change that variable in the keys file, or take it out of %s "+
			"in /settings.", entry, strs.And(held), agentconfig.Fallbacks, agentconfig.Fallbacks)
	}
	return nil
}

// chainAnswers sends one short request to each valid fallback model concurrently and checks that the model it names answered.
func (c checks) chainAnswers(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, check := range c.agent.CheckFallbacks(ctx, cfg, true).GetResults() {
		entry := check.GetEntry()
		switch {
		case check.Answered == nil:
			// An entry that does not resolve is reported by the agent.fallbacks check.
		case check.GetErrorClass() == "model_mismatch":
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Fallback " + entry + " answered as another model",
				Detail: check.GetError(), Key: "swapped:" + entry,
				Fix: "Check the model name of " + entry + " in the fallback models, or pick another model with /model."})
		case !check.GetAnswered():
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Fallback " + entry + " did not respond", Detail: check.GetError(),
				Key: "silent:" + entry, Fix: "Check " + check.GetProvider() + "'s key and credit in /providers, or remove " + entry +
					" from the fallback models."})
		default:
			out = append(out, doctor.Finding{Status: doctor.Good, Text: "Fallback " + entry + " responded",
				Detail: "answered in " + strs.Span(time.Duration(check.GetLatencyMs())*time.Millisecond), Key: "answers:" + entry})
		}
	}
	return out, nil
}
