package doctor

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/models"
)

// Every model a setting of the profile picks that the guards warn of and nobody accepted: one the settings never allow is refused wherever
// it is used, and one a person never confirmed for good is refused by every run nobody watches, such as a scheduled job's. The guards may
// ask a provider its prices
func (c checks) guards(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, picked := range c.models.Picked(cfg) {
		g := c.models.Guards(ctx, cfg, models.Pick{Route: picked.Route})
		model, key := picked.Route.Model, picked.Key+":"+picked.Route.Model
		if never := g.Never(); len(never) > 0 {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: model + ", picked as " + picked.Where + ", is refused wherever it is used",
				Detail: warnings(never), Key: key,
				Fix: "Pick another model in " + picked.Where + " in /settings, or change Model guards there to allow it."})
			continue
		}
		stopping := g.Stopping()
		if len(stopping) == 0 {
			continue
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: model + ", picked as " + picked.Where + ", is one the guards warn of, so " +
			"runs nobody watches refuse it", Detail: warnings(stopping), Key: key,
			Fix: "Confirm it, which adds it to Models not asked about in Model guards of /settings, or pick another model in " + picked.Where +
				". " + g.Text(),
			Repair: func(context.Context) (string, error) {
				if err := c.models.Allow(cfg, g); err != nil {
					return "", err
				}
				return "Added " + model + " to Models not asked about, so runs nobody watches use it.", nil
			}})
	}
	return out, nil
}

// Headings of the warnings as a list said in words
func warnings(said []models.Warning) string {
	titles := make([]string, len(said))
	for i, w := range said {
		titles[i] = w.Title
	}
	return strings.Join(titles, ", ")
}
