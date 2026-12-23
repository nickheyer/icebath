package securityguidance

import (
	"context"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/securityguidance/guidance"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	guidance *guidance.Guidance
}

func registerDoctor(registry *doctor.Registry, g *guidance.Guidance) {
	registry.Register(checks{guidance: g})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "security_guidance.rules", Title: "Security guidance", Area: doctor.AreaSafety, Order: 60, Run: c.rules}}
}

// rules verifies that all security guidance patterns compile and reports active environment overrides.
func (c checks) rules(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	broken := c.guidance.Broken()
	if len(broken) > 0 {
		names := make([]string, 0, len(broken))
		for name := range broken {
			names = append(names, name)
		}
		slices.Sort(names)
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Invalid security guidance patterns will not trigger warnings",
			Detail: strings.Join(names, ", "), Fix: "This build of icebath has a broken pattern. Update icebath.", Key: "broken"})
	}
	if over := guidance.Overrides(cfg); len(over) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Environment variables override security guidance settings",
			Detail: strs.And(over), Fix: "Unset them in the profile .env to let config settings control behavior.", Key: "overrides"})
	}
	if len(out) == 0 && guidance.On(cfg) {
		active, _ := guidance.Counted(c.guidance.Standings(cfg))
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Security guidance checks agent writes against " +
			strs.Count(active, "pattern")})
	}
	return out, nil
}
