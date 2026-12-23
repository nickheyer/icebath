package doctor

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	lmstudioconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/loader"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	providers   *provider.Registry
	credentials *credentials.Registry
}

// Register adds the LM Studio health check to the doctor registry.
func Register(registry *doctor.Registry, providers *provider.Registry, creds *credentials.Registry) {
	registry.Register(checks{providers: providers, credentials: creds})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "lmstudio.server", Title: "LM Studio", Area: doctor.AreaModels, Order: 62, Reach: doctor.Online,
		Limit: 30 * time.Second, Run: c.server}}
}

// server checks configured LM Studio providers, loaded models, and primary model context limits.
func (c checks) server(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	keyed, primary, hasPrimary := c.providers.Primary()
	var out []doctor.Finding
	asked := 0
	for _, instance := range c.providers.Instances(cfg) {
		if instance.Spec.Name != lmstudioconfig.Name {
			continue
		}
		asked++
		route, err := c.credentials.Route(ctx, instance, "", nil)
		if err != nil {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: instance.Label() + " cannot be reached with the current provider settings",
				Detail: doctor.Said(err), Key: instance.ID + ":route", Fix: "Check the LM Studio provider in /providers."})
			continue
		}
		holding, err := loader.Holding(ctx, cfg, route)
		if err != nil {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: instance.Label() + " did not respond at " + route.Shown(),
				Detail: doctor.Said(err), Key: instance.ID + ":answer",
				Fix: "Start the LM Studio server (Developer -> Start server) or fix the provider URL in /providers."})
			continue
		}
		loaded := make([]string, 0, len(holding))
		for _, model := range slices.Sorted(maps.Keys(holding)) {
			if n := holding[model]; n > 0 {
				loaded = append(loaded, fmt.Sprintf("%s (%s tokens)", model, strs.Thousands(n)))
			} else {
				loaded = append(loaded, model)
			}
		}
		if len(loaded) > 0 {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: instance.Label() + " has " + strs.Count(len(loaded), "model") + " loaded",
				Detail: strings.Join(loaded, ", "), Key: instance.ID + ":loaded"})
		}
		if !hasPrimary || cfg.GetString(keyed) != instance.ID {
			continue
		}
		model := strings.TrimSpace(cfg.GetString(primary))
		if model == "" {
			continue
		}
		most, listed, err := loader.Most(ctx, cfg, route, model)
		switch {
		case err != nil:
		case !listed:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "LM Studio is missing default model " + model,
				Key: instance.ID + ":model", Fix: "Download " + model + " in LM Studio, or select an available model in /model."})
		case most > 0 && instance.Settings.GetInt(lmstudioconfig.Context) > most:
			out = append(out, doctor.Finding{Status: doctor.Note, Text: fmt.Sprintf("%s supports at most %s tokens, which is less than Context size", model,
				strs.Thousands(most)), Key: instance.ID + ":context",
				Fix: "Loaded with " + strs.Thousands(most) + " tokens. Lower Context size on the LM Studio provider in /providers."})
		}
	}
	if asked > 0 && !slices.ContainsFunc(out, doctor.Finding.Wrong) {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "LM Studio is reachable and serving models"})
	}
	return out, nil
}
