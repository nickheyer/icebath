package doctor

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	lmstudioconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/loader"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	providers   *provider.Registry
	credentials *credentials.Registry
}

// Registers the check of the LM Studio servers of the profile and the models they hold
func Register(registry *doctor.Registry, providers *provider.Registry, creds *credentials.Registry) {
	registry.Register(checks{providers: providers, credentials: creds})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "lmstudio.server", Title: "LM Studio", Area: doctor.AreaModels, Order: 62, Reach: doctor.Online,
		Limit: 30 * time.Second, Run: c.server}}
}

// Each LM Studio provider of the profile: its server answers with its models, the model of new sessions is one it has and the context
// asked fits it. What it holds loaded now, said beside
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
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: instance.Label() + " can't be reached with what the profile keeps of it",
				Detail: doctor.Said(err), Key: instance.ID + ":route", Fix: "Look at the LM Studio provider in /providers."})
			continue
		}
		holding, err := loader.Holding(ctx, cfg, route)
		if err != nil {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: instance.Label() + " does not answer at " + route.Shown(),
				Detail: doctor.Said(err), Key: instance.ID + ":answer",
				Fix: "Start LM Studio's server (Developer, then Start server), or correct the address of the provider in /providers."})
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
			out = append(out, doctor.Finding{Status: doctor.Note, Text: instance.Label() + " holds " + strs.Count(len(loaded), "model") + " loaded",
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
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "LM Studio has no model " + model + ", the model of new sessions",
				Key: instance.ID + ":model", Fix: "Download " + model + " in LM Studio, or pick one it has as the model of new sessions in /model."})
		case most > 0 && instance.Settings.GetInt(lmstudioconfig.Context) > most:
			out = append(out, doctor.Finding{Status: doctor.Note, Text: fmt.Sprintf("%s takes at most %s tokens, fewer than Context size asks", model,
				strs.Thousands(most)), Key: instance.ID + ":context",
				Fix: "It is loaded with " + strs.Thousands(most) + " tokens. Lower Context size on the LM Studio provider in /providers."})
		}
	}
	if asked > 0 && !slices.ContainsFunc(out, doctor.Finding.Wrong) {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "LM Studio answers with its models"})
	}
	return out, nil
}
