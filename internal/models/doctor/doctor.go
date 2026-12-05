package doctor

import (
	"cmp"
	"context"
	"strings"
	"time"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/models"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
)

type checks struct {
	models *models.Models
}

// Register registers the checks of the models.dev registry the profile reads, and of the models its settings pick that the guards warn
// of.
func Register(host *doctor.Doctor, m *models.Models) {
	host.Register(checks{models: m})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "models.dev", Title: "Model details from models.dev", Area: doctor.AreaModels, Order: 50, Reach: doctor.Online,
		Limit: time.Minute, Run: c.dev},
		{Name: "models.guards", Title: "Models with guard warnings", Area: doctor.AreaModels, Order: 55, Reach: doctor.Online, Limit: time.Minute,
			Run: c.guards}}
}

// dev asks the models.dev registry now. When it can't be read, models that their provider's listing does not describe have no window,
// price or abilities except the profile's overrides.
func (c checks) dev(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !cfg.GetBool(modelsconfig.DevEnabled) {
		return []doctor.Finding{{Status: doctor.Note, Text: "Model details are not fetched from models.dev", Key: "off",
			Fix: "Turn on Fetch details in Model list in /settings, so models that their provider's list does not describe get windows, " +
				"prices and abilities."}}, nil
	}
	// The address is shown as the settings write it, every ${NAME} kept
	address := cmp.Or(strings.TrimSpace(cast.ToString(cfg.Written(modelsconfig.DevURL))), strings.TrimSpace(cfg.GetString(modelsconfig.DevURL)))
	if err := c.models.RefreshDev(cfg); err != nil {
		return []doctor.Finding{{Status: doctor.Warn, Text: "The models.dev registry at " + address + " is unreachable, so models that their " +
			"provider's list does not describe use the default window and have no price", Detail: doctor.Said(err), Key: "unreachable",
			Fix: "Check that this computer can reach " + address + ", through the profile's proxy if it is set, or correct Details address " +
				"in Model list in /settings."}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "The models.dev registry answers"}}, nil
}
