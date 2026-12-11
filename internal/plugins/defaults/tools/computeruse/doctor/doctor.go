package doctor

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	cuconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/cua"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/drivers"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	driver  *cua.Driver
	catalog *drivers.Catalog
}

func Register(registry *doctor.Registry, driver *cua.Driver, catalog *drivers.Catalog) {
	registry.Register(checks{driver: driver, catalog: catalog})
}

// Checks registers the computer use driver health check if enabled.
func (c checks) Checks(cfg *config.Config) []doctor.Check {
	if slices.Contains(cfg.GetStringSlice(toolsconfig.Disabled), tools.Name) {
		return nil
	}
	return []doctor.Check{{Name: "computeruse.driver", Title: "Computer use", Area: doctor.AreaTools, Order: 50, Limit: time.Minute,
		Run: c.health}}
}

// health runs driver health checks and maps failed items to doctor findings. An extension driver is checked for whether it can run,
// since cua-driver checks do not apply to it.
func (c checks) health(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if drivers.Selected(cfg) != cuconfig.Cua {
		d, err := c.catalog.Active(cfg)
		switch {
		case err != nil:
			return []doctor.Finding{{Status: doctor.Warn, Text: "Computer use can't run", Detail: strs.Opening(err.Error()), Key: "driver",
				Fix: strs.Full(err.Error())}}, nil
		case d.Available(ctx, cfg):
			return []doctor.Finding{{Status: doctor.Good, Text: "The " + d.Title + " driver from the " + d.From + " extension can run"}}, nil
		}
		return []doctor.Finding{{Status: doctor.Warn, Text: "The " + d.Title + " driver cannot run", Key: "driver",
			Fix: "Check the " + d.From + " extension in /extensions, or choose another Driver in computer use settings."}}, nil
	}
	report, _, err := c.driver.Health(ctx, cfg, nil, nil)
	if unhealthy, ok := errors.AsType[*cua.Unhealthy](err); ok {
		return []doctor.Finding{{Status: doctor.Warn, Text: "Computer use can't run", Detail: strs.Opening(unhealthy.Text), Key: "unhealthy",
			Fix: strs.Full(join(append([]string{unhealthy.Text}, unhealthy.Fix...)))}}, nil
	}
	if err != nil {
		return nil, err
	}
	checked, overall := cua.Checks(report)
	var out []doctor.Finding
	for _, check := range checked {
		if check.Status != "fail" {
			continue
		}
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "cua-driver: " + strs.Opening(check.Message), Detail: check.Name,
			Fix: strs.Full(check.Hint), Key: check.Name})
	}
	switch {
	case len(out) > 0:
	case overall == "ok":
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "cua-driver works"})
	default:
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "cua-driver is partially working", Key: "degraded",
			Fix: "Run Health in /computer to inspect individual checks."})
	}
	return out, nil
}

// join concatenates normalized sentences with single spaces.
func join(sentences []string) string {
	var out string
	for _, sentence := range sentences {
		if sentence = strs.Full(sentence); sentence != "" {
			if out != "" {
				out += " "
			}
			out += sentence
		}
	}
	return out
}
