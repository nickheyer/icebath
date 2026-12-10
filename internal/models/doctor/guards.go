package doctor

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/models"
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
