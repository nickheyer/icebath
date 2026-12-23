package setup

import (
	"context"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/internal/setup"
	"github.com/lotekrelay/icebath/v2/pkg/firstrun"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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

// look checks for unimported local agent setups on the server host, or summarizes profile import history for remote callers.
func (s steps) look(_ context.Context, cfg *config.Config, caller setup.Caller) firstrun.Found {
	if !caller.Here {
		return s.remoteLook(cfg)
	}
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

// remoteLook summarizes previously imported source titles from the profile record without scanning the server host filesystem.
func (s steps) remoteLook(cfg *config.Config) firstrun.Found {
	record, err := migrate.Read(cfg)
	if err != nil {
		return firstrun.Found{Done: true, Said: pasteSaid}
	}
	titles := map[string]string{}
	for _, source := range s.migrate.Sources() {
		titles[source.Name] = source.Title
	}
	var brought []string
	for _, each := range record.Places() {
		// A place stands while any import from it is not undone, even when its newest one is.
		if _, ok := record.Last(each.Source, each.Place); !ok {
			continue
		}
		title := each.Title
		if title == "" {
			title = titles[each.Source]
		}
		if title == "" {
			title = each.Source
		}
		if title != "" && !slices.Contains(brought, title) {
			brought = append(brought, title)
		}
	}
	if len(brought) > 0 {
		return firstrun.Found{Done: true, Said: "Already imported: " + strs.And(brought) + "."}
	}
	return firstrun.Found{Done: true, Said: pasteSaid}
}

// pasteSaid tells a caller elsewhere how it imports: a chat can only list imports, and an icebath client pastes an export, since another
// app's files are read only for a client on the computer that runs icebath.
const pasteSaid = "Use /migrate paste in an icebath client to import from an exported prompt reply."
