package doctor

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// guards reports configured models that trigger model guard warnings or blocks.
func (c checks) guards(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, picked := range c.models.Picked(cfg) {
		g := c.models.Guards(ctx, cfg, models.Pick{Route: picked.Route})
		model, key := picked.Route.Model, picked.Key+":"+picked.Route.Model
		if never := g.Never(); len(never) > 0 {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: model + " (" + picked.Where + ") is blocked by Model safeguards",
				Detail: warnings(never), Key: key,
				Fix: "Choose another model for " + picked.Where + " in /settings, or update Model safeguards to allow it."})
			continue
		}
		stopping := g.Stopping()
		if len(stopping) == 0 {
			continue
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: model + " (" + picked.Where + ") triggers guard warnings and will be " +
			"blocked in unattended runs", Detail: warnings(stopping), Key: key,
			Fix: "Approve it (adding it to Approved models under Model safeguards in /settings) or choose another model for " + picked.Where +
				". " + g.Text(),
			Repair: func(context.Context) (string, error) {
				if err := c.models.Allow(cfg, g); err != nil {
					return "", err
				}
				return "Added " + model + " to Approved models so unattended runs can use it.", nil
			}})
	}
	return out, nil
}

// warnings joins warning titles into a comma-separated list.
func warnings(said []models.Warning) string {
	titles := make([]string, len(said))
	for i, w := range said {
		titles[i] = w.Title
	}
	return strings.Join(titles, ", ")
}

// retired reports configured models their provider no longer serves or marks as deprecated, asking each provider for a fresh model list.
func (c checks) retired(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, retired := range c.models.Retired(ctx, cfg, true) {
		finding := doctor.Finding{Status: doctor.Note, Text: retired.Route.Model + " (" + retired.Where + ") is deprecated by " + retired.Label,
			Detail: retired.Text, Key: "retired:" + retired.Key + ":" + retired.Route.Model,
			Fix: "Choose another model for " + retired.Where + " in /settings."}
		if retired.Gone {
			finding.Status = doctor.Warn
			finding.Text = retired.Route.Model + " (" + retired.Where + ") is no longer served by " + retired.Label
		}
		if len(retired.Suggestions) > 0 {
			finding.Fix += " " + retired.Label + " lists " + strs.Or(retired.Suggestions) + "."
		}
		// A replacement the provider itself names in its refusal is applied on request, like a vendor's migration.
		if retired.Gone && retired.Named && len(retired.Suggestions) == 1 {
			picked, to := retired.Picked, retired.Suggestions[0]
			finding.Repair = func(context.Context) (string, error) {
				if err := c.models.Move(cfg, picked, to); err != nil {
					return "", err
				}
				return "Changed " + picked.Where + " from " + picked.Route.Model + " to " + to + ", the model " + retired.Label + " names instead.", nil
			}
		}
		out = append(out, finding)
	}
	return out, nil
}
