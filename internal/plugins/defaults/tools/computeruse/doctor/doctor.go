package doctor

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/cua"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	driver *cua.Driver
}

func Register(registry *doctor.Registry, driver *cua.Driver) {
	registry.Register(checks{driver: driver})
}

// The health of the driver, for a profile that has computer use turned on
func (c checks) Checks(cfg *config.Config) []doctor.Check {
	if slices.Contains(cfg.GetStringSlice(toolsconfig.Disabled), tools.Name) {
		return nil
	}
	return []doctor.Check{{Name: "computeruse.driver", Title: "Computer use", Area: doctor.AreaTools, Order: 50, Limit: time.Minute,
		Run: c.health}}
}

// The driver's health report with the checks icebath adds, each failed check a finding with what to do: the grants of macOS, the
// displays, the services that should run it
func (c checks) health(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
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
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "cua-driver works only in part", Key: "degraded",
			Fix: "Run Health in /computer to see each of its checks."})
	}
	return out, nil
}

// Sentences joined into one text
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
