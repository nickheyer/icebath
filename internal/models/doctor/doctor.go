package doctor

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/models"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
)

type checks struct {
	models *models.Models
}

// Registers the checks of the online lists of models the profile reads, and of the models its settings pick that the guards warn of
func Register(host *doctor.Doctor, m *models.Models) {
	host.Register(checks{models: m})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "models.catalog", Title: "Online list of models", Area: doctor.AreaModels, Order: 50, Reach: doctor.Online,
		Limit: time.Minute, Run: c.catalog},
		{Name: "models.guards", Title: "Models the guards warn of", Area: doctor.AreaModels, Order: 55, Reach: doctor.Online, Limit: time.Minute,
			Run: c.guards}}
}

// Every address the profile reads a list of models from, asked now: one the profile set that does not answer with a list is wrong, as
// the pickers then offer another list than the one asked for; icebath's own failing is worked around by its copy on GitHub
func (c checks) catalog(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	sources := c.models.CatalogSources(cfg)
	if len(sources) == 0 {
		return nil, nil
	}
	var out []doctor.Finding
	answered := 0
	for _, source := range sources {
		err := c.models.AskCatalog(ctx, cfg, source)
		switch {
		case err == nil:
			answered++
		case source.Provider != "":
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The list of models of " + source.Provider + " does not answer at " +
				source.Shown, Detail: doctor.Said(err), Key: "provider:" + source.Provider,
				Fix: "Correct its address under Provider catalogs in Model list, then Online list, in /settings, or remove it, and the " +
					"pickers of " + source.Provider + " use the main list."})
		case source.Set:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The list of models does not answer at " + source.Shown + ", so the " +
				"pickers offer icebath's own", Detail: doctor.Said(err), Key: "address",
				Fix: "Correct Fetch address in Model list, then Online list, in /settings, or clear it to read icebath's own list."})
		default:
			mirror := models.CatalogSource{Address: modelsconfig.MirrorCatalogURL, Shown: modelsconfig.MirrorCatalogURL}
			if c.models.AskCatalog(ctx, cfg, mirror) == nil {
				out = append(out, doctor.Finding{Status: doctor.Note, Text: "icebath.app does not answer with the list of models, so its " +
					"copy on GitHub is read", Detail: doctor.Said(err), Key: "site"})
				continue
			}
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Neither icebath.app nor its copy on GitHub answers with the list " +
				"of models, so the pickers offer the copy kept last or the one icebath ships", Detail: doctor.Said(err), Key: "site",
				Fix: "Check that this computer reaches icebath.app and raw.githubusercontent.com, through the proxy of the profile if it " +
					"has one."})
		}
	}
	if answered == len(sources) {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Every list of models the profile reads answers"})
	}
	return out, nil
}
