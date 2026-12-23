package doctor

import (
	"cmp"
	"context"
	"strings"
	"time"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/models"
	modelsconfig "github.com/lotekrelay/icebath/v2/internal/models/config"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

type checks struct {
	models *models.Models
}

// Register registers doctor checks for models.dev connectivity, model guard warnings, and retired models.
func Register(host *doctor.Doctor, m *models.Models) {
	host.Register(checks{models: m})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "models.dev", Title: "Model details from models.dev", Area: doctor.AreaModels, Order: 50, Reach: doctor.Online,
		Limit: time.Minute, Run: c.dev},
		{Name: "models.guards", Title: "Models with guard warnings", Area: doctor.AreaModels, Order: 55, Reach: doctor.Online, Limit: time.Minute,
			Run: c.guards},
		{Name: "models.catalog", Title: "Model catalogs", Area: doctor.AreaModels, Order: 52, Reach: doctor.Online, Limit: time.Minute,
			Run: c.catalogs},
		{Name: "models.retired", Title: "Retired or deprecated models", Area: doctor.AreaModels, Order: 56, Reach: doctor.Online,
			Limit: time.Minute, Run: c.retired}}
}

// dev checks models.dev reachability and reports when details fetching is disabled.
func (c checks) dev(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !cfg.GetBool(modelsconfig.DevEnabled) {
		return []doctor.Finding{{Status: doctor.Note, Text: "Model details are not fetched from models.dev", Key: "off",
			Fix: "Enable Fetch details under Model list in /settings so models missing from provider listings get context limits, prices, and " +
				"capabilities."}}, nil
	}
	// Display the configured unexpanded address.
	address := cmp.Or(strings.TrimSpace(cast.ToString(cfg.Written(modelsconfig.DevURL))), strings.TrimSpace(cfg.GetString(modelsconfig.DevURL)))
	if err := c.models.RefreshDev(cfg); err != nil {
		return []doctor.Finding{{Status: doctor.Warn, Text: "The models.dev registry at " + address + " is unreachable. Models missing from " +
			"provider listings will use default context limits and have no pricing", Detail: doctor.Said(err), Key: "unreachable",
			Fix: "Verify connectivity to " + address + " (through the profile proxy if configured) or update Details address under Model list " +
				"in /settings."}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "The models.dev registry is reachable"}}, nil
}

// catalogs fetches every configured model catalog again and reports any that cannot be read.
func (c checks) catalogs(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if err := c.models.RefreshCatalogs(ctx, cfg); err != nil {
		return []doctor.Finding{{Status: doctor.Warn, Text: "A model catalog cannot be read, so model lists keep their last catalog order and " +
			"descriptions", Detail: doctor.Said(err), Key: "unreadable",
			Fix: "Check the catalog address in /settings " + modelsconfig.CatalogURL + ", or providers.<provider>." + providerconfig.CatalogURL +
				", and that it serves a version 1 catalog."}}, nil
	}
	return nil, nil
}
