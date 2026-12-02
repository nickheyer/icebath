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
		About: "Settings, memory, skills, MCP servers and more of another agent program, brought in once you saw what comes and said so."},
		Look: s.look}}
}

// The setups of other agent programs on this computer the profile never brought in, each with where it is kept; one brought in already
// is done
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
		return firstrun.Found{Done: len(brought) > 0, Offers: left, Said: "The setup of " + strs.And(left) + " can come in."}
	case len(brought) > 0:
		return firstrun.Found{Done: true, Said: "The setup of " + strs.And(brought) + " was brought in."}
	}
	return firstrun.Found{Done: true, Said: "No other agent's setup is on this computer. /migrate brings one in from what it exported."}
}
