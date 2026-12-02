package doctor

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	auxiliary *auxiliary.Auxiliary
	providers *provider.Registry
}

// Registers the check of the helper models the side jobs of the profile run on
func Register(host *doctor.Doctor, ax *auxiliary.Auxiliary, providers *provider.Registry) {
	host.Register(checks{auxiliary: ax, providers: providers})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "auxiliary.tasks", Title: "Helper models", Area: doctor.AreaModels, Order: 40, Run: c.tasks},
		{Name: "auxiliary.speeds", Title: "Helper speeds", Area: doctor.AreaModels, Order: 41, Run: c.speeds}}
}

// Side jobs whose Speed asks for a tier the model they are held to does not have on its provider, whose calls then go at the usual tier,
// and a Speed that names no speed. A job whose model is picked at each call, the session's first, says the tier of its last call in Status
func (c checks) speeds(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, task := range c.auxiliary.Of(cfg) {
		word := strings.ToLower(strings.TrimSpace(cfg.GetString(task.Key(auxiliaryconfig.Speed))))
		tier, err := provider.Tier(word)
		switch {
		case word == "":
			continue
		case err != nil || tier != "" && !provider.StaticTier(tier):
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Speed of " + strs.Lower(task.Title) + " is " + word + ", which is no " +
				"speed icebath knows, so its calls go at normal speed", Key: "speed:" + task.Name,
				Fix: "Pick Normal, Slow, Fast or Ultrafast for Speed of " + strs.Lower(task.Title) + " under Helper models in /settings."})
			continue
		case tier == "":
			continue
		}
		if model, where, untiered := c.untiered(cfg, task, word, tier); untiered {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: task.Title + " asks for the " + provider.TierWord(tier) + " tier, which " +
				model + " does not have on " + where, Detail: "its calls go at the usual tier", Key: "untiered:" + task.Name,
				Fix: "Pick a model that has it for " + strs.Lower(task.Title) + " under Helper models in /settings, or set its Speed to Normal."})
		}
	}
	if len(out) == 0 {
		return []doctor.Finding{{Status: doctor.Good, Text: "Every helper model that names a speed has it where it runs"}}, nil
	}
	return out, nil
}

// The model and where the task's calls go when they lack the tier there, as its settings hold them and its calls name them: a server of
// the person's own, a provider of the profile with its model, the profile's own model for a job run as a session that names none; false
// where the model has the tier, or the route is picked at each call, the session's model first
func (c checks) untiered(cfg *config.Config, task auxiliary.Task, word, tier string) (string, string, bool) {
	model := strings.TrimSpace(cfg.GetString(task.Key(auxiliaryconfig.Model)))
	if base := strings.TrimSpace(cfg.GetString(task.Key(auxiliaryconfig.BaseURL))); base != "" {
		if model == "" || len(provider.TierFields(model, auxiliaryconfig.Custom, base, tier)) > 0 {
			return "", "", false
		}
		return model, provider.Hostname(base), true
	}
	name := strings.TrimSpace(cfg.GetString(task.Key(auxiliaryconfig.Provider)))
	switch strings.ToLower(name) {
	case auxiliaryconfig.Main, auxiliaryconfig.Custom:
		return "", "", false
	case "", auxiliaryconfig.Auto:
		if !task.Session {
			return "", "", false
		}
		name = ""
	}
	return c.providers.Untiered(cfg, name, model, word)
}

// Side jobs whose settings name a provider the profile does not have, which then run on the main model; the setting is cleared on repair,
// so they do so by choice
func (c checks) tasks(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, task := range c.auxiliary.Of(cfg) {
		held := auxiliary.Held(cfg, c.providers, task.Name)
		if held.Missing == "" {
			continue
		}
		key := task.Key(auxiliaryconfig.Provider)
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: task.Title + " names the provider " + held.Missing + ", which the profile does " +
			"not have", Detail: "it runs on the main model", Key: "missing:" + task.Name,
			Fix: "Pick a provider for " + strs.Lower(task.Title) + " under Helper models in /settings, or add " + held.Missing + " in /providers.",
			Repair: func(context.Context) (string, error) {
				return task.Title + " runs on the main model", cfg.Set(key, "")
			}})
	}
	return out, nil
}
