package securityguidance

import (
	"context"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/guidance"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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

// Whether every pattern of security guidance compiled, and the variables of the environment that override its settings. Nothing to say
// while it is off by its setting
func (c checks) rules(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	broken := c.guidance.Broken()
	if len(broken) > 0 {
		names := make([]string, 0, len(broken))
		for name := range broken {
			names = append(names, name)
		}
		slices.Sort(names)
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Patterns of security guidance that do not compile warn of nothing",
			Detail: strings.Join(names, ", "), Fix: "This build of icebath carries a broken pattern; update icebath.", Key: "broken"})
	}
	if over := guidance.Overrides(cfg); len(over) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Variables of the environment override the settings of security guidance",
			Detail: strs.And(over), Fix: "Unset them in the profile's .env when the settings are to decide.", Key: "overrides"})
	}
	if len(out) == 0 && guidance.On(cfg) {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Security guidance checks what the agent writes with " +
			strs.Count(len(guidance.Rules), "pattern")})
	}
	return out, nil
}
