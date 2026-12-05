package setup

import (
	"context"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/internal/setup"
	"github.com/nickheyer/icebath/v2/pkg/firstrun"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type steps struct {
	migrate *migrate.Migrate
}

// Registers the step of bringing in the setup of another agent program found on this computer, such as Claude Code, Codex or OpenClaw
func Register(host *setup.Setup, mg *migrate.Migrate) {
	host.Register(steps{migrate: mg})
}

func (s steps) Steps(*config.Config) []setup.Step {
	return []setup.Step{{Step: firstrun.Step{ID: "import", Title: "Another agent's setup", Order: 90, Slash: "/migrate",
		Ways:  []string{firstrun.Import},
		About: "Import settings, memory, skills, MCP servers and more from another agent program after you review the plan."},
		Look: s.look}}
}

// look lists other agent programs' setups on this computer that the profile has not brought in, each with its location. A setup that
// was brought in already counts as done.
func (s steps) look(_ context.Context, cfg *config.Config) firstrun.Found {
	var left, brought []string
	for _, found := range s.migrate.Found(cfg) {
		for _, spot := range found.Places {
			if spot.Last.ID != "" {
				if !slices.Contains(brought, found.Source.Title) {
					brought = append(brought, found.Source.Title)
				}
				continue
			}
			left = append(left, found.Source.Title+" in "+migrate.Where(spot.Place))
		}
	}
	switch {
	case len(left) > 0:
		return firstrun.Found{Done: len(brought) > 0, Offers: left, Said: "Ready to bring in: " + strs.And(left) + "."}
	case len(brought) > 0:
		return firstrun.Found{Done: true, Said: "Already brought in: " + strs.And(brought) + "."}
	}
	return firstrun.Found{Done: true, Said: "No other agent's setup is on this computer. /migrate can bring in a setup from an agent's export."}
}
