package doctor

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/server"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	agent     *server.Agent
	providers *provider.Registry
}

func Register(registry *doctor.Registry, agent *server.Agent, providers *provider.Registry, host *terminal.Terminal) {
	registry.Register(checks{agent: agent, providers: providers})
	registry.Register(attaching{terminal: host})
}

// Finding of a model its provider no longer serves, nil for one it does
func (c checks) delisted(route provider.Route, what string) *doctor.Finding {
	spec, ok := c.providers.RouteSpec(route)
	if !ok || !slices.Contains(spec.Delisted, strings.ToLower(route.Model)) {
		return nil
	}
	return &doctor.Finding{Status: doctor.Warn, Text: what + " " + route.Model + " is no longer served by " + spec.DisplayName,
		Key: "delisted:" + route.Model, Fix: "Choose another model with /model."}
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
		{Name: "agent.silent", Title: "Retries of silent replies", Area: doctor.AreaModels, Order: 33, Run: silent},
	}
}

// Whether a reply outlasts a provider that fails after every retry: waited out and tried again, or taken over by a fallback model
func recovery(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	tries := cfg.GetInt(agentconfig.RecoveryTries)
	switch chain := len(cfg.GetStringSlice(agentconfig.Fallbacks)); {
	case tries <= 0 && chain == 0:
		return []doctor.Finding{{Status: doctor.Note, Text: "A reply ends as soon as its provider fails after every retry", Key: "unguarded",
			Fix: "Set Recovery tries in /settings so the agent waits and tries again, or add fallback models with /model."}}, nil
	case tries <= 0:
		return []doctor.Finding{{Status: doctor.Note, Text: "A reply ends once every fallback model failed, with no wait to try again", Key: "off",
			Fix: "Set Recovery tries in /settings so the agent waits and tries again."}}, nil
	}
	detail := strs.Count(tries, "wait")
	if total := cfg.GetDuration(agentconfig.RecoveryWait); total > 0 {
		detail += ", " + strs.Span(total) + " in all"
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "A provider that fails after every retry and fallback is waited out", Detail: detail}}, nil
}

// Whether the model new sessions answer with can be reached: its provider is known and has a credential
func (c checks) model(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	route, err := c.agent.MainRoute(cfg)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "New sessions have no model that can answer", Detail: doctor.Said(err),
			Fix: "Choose a model with /model, or set up its provider in /providers.", Key: "unrouted"}}, nil
	}
	if gone := c.delisted(route, "The model in use"); gone != nil {
		return []doctor.Finding{*gone}, nil
	}
	shown := route.Provider
	if instance, ok := c.providers.Instance(cfg, route.Provider); ok {
		shown = instance.Label()
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "New sessions answer with " + route.Model, Detail: shown}}, nil
}

// Whether the model new sessions answer with replies to a word, and how soon
func (c checks) answer(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	route, err := c.agent.MainRoute(cfg)
	if err != nil {
		return nil, nil
	}
	took, err := c.agent.Ping(ctx, cfg, route)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: route.Model + " does not answer", Detail: doctor.Said(err), Key: "silent",
			Fix: "Check the key and the credit of " + route.Provider + " in /providers, or choose another model with /model."}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: route.Model + " answers", Detail: "first words in " + strs.Span(took.Round(10*time.Millisecond))}}, nil
}

// Whether each entry of the fallback chain routes: one written wrong, naming no provider of the profile or one with no credential is left
// out of the chain, and is taken out of it on repair
func (c checks) fallbacks(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	chain := c.agent.Fallbacks(cfg)
	var out []doctor.Finding
	routed := 0
	for i, item := range chain {
		if item.Err == nil {
			if gone := c.delisted(item.Route, fmt.Sprintf("Fallback %d,", i+1)); gone != nil {
				out = append(out, *gone)
			}
			routed++
			continue
		}
		entry := item.Entry
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: fmt.Sprintf("Fallback %d, %s, is left out of the chain", i+1, entry),
			Detail: doctor.Said(item.Err), Key: "unrouted:" + entry,
			Fix: "Correct " + entry + " in the fallback models with /model, set up its provider in /providers, or take it out.",
			Repair: func(context.Context) (string, error) {
				return "Took " + entry + " out of the fallback models", drop(cfg, entry)
			}})
	}
	if routed > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Count(routed, "fallback model") + " can take over when the main one fails"})
	}
	return out, nil
}

// Takes the entry out of the fallback chain, the others kept as the settings write them. An item that reads as the entry among others,
// such as a variable that holds several models, is put in its place as the others it reads as
func drop(cfg *config.Config, entry string) error {
	kept := []any{}
	for _, item := range cfg.Items(agentconfig.Fallbacks) {
		if !slices.Contains(item.Used, entry) {
			kept = append(kept, item.Raw)
			continue
		}
		for _, used := range item.Used {
			if used != entry {
				kept = append(kept, used)
			}
		}
	}
	return cfg.Set(agentconfig.Fallbacks, kept)
}

// Whether each fallback model that routes replies to a word, asked side by side
func (c checks) chainAnswers(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	chain := slices.DeleteFunc(c.agent.Fallbacks(cfg), func(item server.Fallback) bool { return item.Err != nil })
	out := make([]doctor.Finding, len(chain))
	var group sync.WaitGroup
	for i, item := range chain {
		group.Go(func() {
			took, err := c.agent.Ping(ctx, cfg, item.Route)
			if err != nil {
				out[i] = doctor.Finding{Status: doctor.Fail, Text: "Fallback " + item.Entry + " does not answer", Detail: doctor.Said(err),
					Key: "silent:" + item.Entry, Fix: "Check the key and the credit of " + item.Route.Provider + " in /providers, or take " +
						item.Entry + " out of the fallback models."}
				return
			}
			out[i] = doctor.Finding{Status: doctor.Good, Text: "Fallback " + item.Entry + " answers",
				Detail: "first words in " + strs.Span(took.Round(10*time.Millisecond)), Key: "answers:" + item.Entry}
		})
	}
	group.Wait()
	return out, nil
}
