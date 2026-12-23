package doctor

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	auxiliaryconfig "github.com/lotekrelay/icebath/v2/internal/auxiliary/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	auxiliary *auxiliary.Auxiliary
	providers *provider.Registry
}

// Register adds doctor checks for auxiliary task provider and speed configurations.
func Register(host *doctor.Doctor, ax *auxiliary.Auxiliary, providers *provider.Registry) {
	host.Register(checks{auxiliary: ax, providers: providers})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "auxiliary.tasks", Title: "Helper models", Area: doctor.AreaModels, Order: 40, Run: c.tasks},
		{Name: "auxiliary.speeds", Title: "Helper speeds", Area: doctor.AreaModels, Order: 41, Run: c.speeds}}
}

// speeds reports tasks with unrecognized Speed values or models that do not support the requested speed tier.
func (c checks) speeds(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, task := range c.auxiliary.Of(cfg) {
		word := strings.ToLower(strings.TrimSpace(cfg.GetString(task.Key(auxiliaryconfig.Speed))))
		tier, err := provider.Tier(word)
		switch {
		case word == "":
			continue
		case err != nil || tier != "" && !provider.StaticTier(tier):
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: strs.Capital(task.Title) + " speed is " + word + ", which is not " +
				"a known speed; calls run at normal speed", Key: "speed:" + task.Name,
				Fix: "Set Speed for " + strs.Lower(task.Title) + " to Normal, Slow, Fast, or Ultrafast under Helper models in /settings."})
			continue
		case tier == "":
			continue
		}
		if model, where, untiered := c.untiered(ctx, cfg, task, word); untiered {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: task.Title + " requests the " + provider.TierWord(tier) + " tier, which " +
				model + " does not support on " + where, Detail: "calls run at normal speed", Key: "untiered:" + task.Name,
				Fix: "Pick a model that supports it for " + strs.Lower(task.Title) + " under Helper models in /settings, or set Speed to Normal."})
		}
	}
	if len(out) == 0 {
		return []doctor.Finding{{Status: doctor.Good, Text: "All configured helper model speed tiers are supported"}}, nil
	}
	return out, nil
}

// untiered checks whether a task's pinned model lacks the requested speed tier, skipping dynamic/automatic routes.
func (c checks) untiered(ctx context.Context, cfg *config.Config, task auxiliary.Task, word string) (string, string, bool) {
	model := strings.TrimSpace(cfg.GetString(task.Key(auxiliaryconfig.Model)))
	name := strings.TrimSpace(cfg.GetString(task.Key(auxiliaryconfig.Provider)))
	switch name {
	case auxiliaryconfig.Main:
		return "", "", false
	case "", auxiliaryconfig.Auto:
		if !task.Session {
			return "", "", false
		}
		name = ""
	}
	catalog := c.auxiliary.Catalog()
	if catalog == nil {
		return "", "", false
	}
	return c.providers.Untiered(ctx, cfg, catalog, name, model, word)
}

// tasks reports helper jobs configured to use a provider missing from the profile.
func (c checks) tasks(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, task := range c.auxiliary.Of(cfg) {
		held := auxiliary.Held(cfg, c.providers, task.Name)
		if held.Missing == "" {
			continue
		}
		key := task.Key(auxiliaryconfig.Provider)
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: task.Title + " uses provider " + held.Missing + ", which is not in " +
			"this profile", Detail: "falls back to the main model", Key: "missing:" + task.Name,
			Fix: "Pick a provider for " + strs.Lower(task.Title) + " under Helper models in /settings, or add " + held.Missing + " in /providers.",
			Repair: func(context.Context) (string, error) {
				return task.Title + " now uses the main model", cfg.Set(key, "")
			}})
	}
	return out, nil
}
