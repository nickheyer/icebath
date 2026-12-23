package doctor

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	cuconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/cua"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/drivers"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	computerusev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/computeruse/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	driver  *cua.Driver
	catalog *drivers.Catalog
}

// Register adds the computer use health check to registry.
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

// health runs the selected driver's health checks and turns each failed check into a doctor finding. The built-in driver of a
// profile whose sessions run in its sandboxed desktop is the copy that desktop brings, so the program on the server's computer is not
// checked for it. A driver from an extension is checked for whether it can run, and its own checks run when it ships them.
func (c checks) health(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if drivers.Selected(cfg) == cuconfig.Cua {
		if cua.Supported() && c.driver.Desktop.InSandbox(cfg) {
			return []doctor.Finding{{Status: doctor.Good, Text: "cua-driver runs inside this profile's sandboxed desktop"}}, nil
		}
		report, err := c.driver.Doctor(ctx, cfg, nil, nil)
		if err != nil {
			return nil, err
		}
		return findings("cua-driver", report), nil
	}
	d, err := c.catalog.Active(cfg)
	switch {
	case err != nil:
		return []doctor.Finding{{Status: doctor.Warn, Text: "Computer use can't run", Detail: strs.Opening(err.Error()), Key: "driver",
			Fix: strs.Full(err.Error())}}, nil
	case !d.Available(ctx, cfg):
		return []doctor.Finding{{Status: doctor.Warn, Text: "The " + d.Title + " driver cannot run", Key: "driver",
			Fix: "Check the " + d.From + " extension with /extensions, or set " + cuconfig.Backend + " to another driver."}}, nil
	case d.Doctor == nil:
		return []doctor.Finding{{Status: doctor.Good, Text: "The " + d.Title + " driver from the " + d.From + " extension can run"}}, nil
	}
	report, err := d.Doctor(ctx, cfg, nil, nil)
	if err != nil {
		return nil, err
	}
	return findings(d.Title, report), nil
}

// findings turns a driver's health report into doctor findings: one for each failed check, or one that says the driver works, works in
// part, or cannot run. driver is how the finding text refers to the driver.
func findings(driver string, report *computerusev1.DoctorResponse) []doctor.Finding {
	if report.GetVerdict() == computerusev1.Verdict_VERDICT_UNAVAILABLE {
		return []doctor.Finding{{Status: doctor.Warn, Text: "Computer use can't run", Detail: strs.Opening(report.GetProblem()), Key: "unhealthy",
			Fix: join(append([]string{report.GetProblem()}, report.GetFixes()...))}}
	}
	var out []doctor.Finding
	for _, check := range report.GetChecks() {
		if check.GetStatus() != computerusev1.CheckStatus_CHECK_STATUS_FAIL {
			continue
		}
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: driver + ": " + strs.Opening(check.GetDetail()), Detail: check.GetName(),
			Fix: cua.Sentence(check.GetFix()), Key: check.GetName()})
	}
	switch {
	case len(out) > 0:
	case report.GetVerdict() == computerusev1.Verdict_VERDICT_OK:
		out = append(out, doctor.Finding{Status: doctor.Good, Text: driver + " works"})
	default:
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: driver + " is partially working", Key: "degraded",
			Fix: "Run /computer health to see each check."})
	}
	return out
}

// join writes sentences as one text, each a whole sentence, separated by single spaces.
func join(sentences []string) string {
	var out []string
	for _, sentence := range sentences {
		if sentence = cua.Sentence(sentence); sentence != "" {
			out = append(out, sentence)
		}
	}
	return strings.Join(out, " ")
}
