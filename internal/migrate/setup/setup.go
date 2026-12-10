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

// Register adds the first-run setup step for importing other agent configurations.
func Register(host *setup.Setup, mg *migrate.Migrate) {
	host.Register(steps{migrate: mg})
}

func (s steps) Steps(*config.Config) []setup.Step {
	return []setup.Step{{Step: firstrun.Step{ID: "import", Title: "Other agent setup", Order: 90, Slash: "/migrate",
		Ways:  []string{firstrun.Import},
		About: "Import settings, memory, skills, MCP servers, and more from another agent application after reviewing the plan."},
		Look: s.look}}
}

// look checks for unimported local agent setups and reports their status.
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
		return firstrun.Found{Done: len(brought) > 0, Offers: left, Said: "Ready to import: " + strs.And(left) + "."}
	case len(brought) > 0:
		return firstrun.Found{Done: true, Said: "Already imported: " + strs.And(brought) + "."}
	}
	return firstrun.Found{Done: true, Said: "No local agent setups detected. Use /migrate to import from an exported prompt reply."}
}
