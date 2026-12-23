package doctor

import (
	"context"
	"errors"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	migrate *migrate.Migrate
}

// Register adds doctor checks for interrupted imports and upstream source changes.
func Register(host *doctor.Doctor, mg *migrate.Migrate) {
	host.Register(checks{migrate: mg})
}

// Maximum duration allowed for scanning all imported sources.
const long = 2 * time.Minute

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "migrate.unfinished", Title: "Imports from other agents", Area: doctor.AreaSettings, Order: 60, Run: c.unfinished},
		{Name: "migrate.changed", Title: "Imported setups", Area: doctor.AreaSettings, Order: 61, Limit: long, Run: c.changed},
	}
}

// Reports imports that were interrupted before completion.
func (c checks) unfinished(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	record, err := migrate.Read(cfg)
	if err != nil {
		return nil, err
	}
	var out []doctor.Finding
	for _, imp := range record.Imports {
		if imp.State != migrate.Running {
			continue
		}
		landed := 0
		for _, held := range imp.Things {
			if held.Landed != nil {
				landed++
			}
		}
		finding := doctor.Finding{Status: doctor.Warn, Text: "The " + imp.Title + " import was interrupted",
			Detail: strs.Count(landed, "item") + " imported, " + imp.At.Local().Format(time.DateTime),
			Fix:    "Run /migrate again " + imp.Source + " to import the rest, or /migrate undo " + imp.Source + " to revert.",
			Key:    imp.ID, Repair: c.again(cfg, imp)}
		if imp.Place == "" {
			// A pasted export is kept nowhere to read again (Migrate.Again refuses it): pasting it again imports the items it did not
			// bring yet, so there is nothing for /doctor to repair here.
			finding.Fix = "Paste the " + imp.Title + " export again with /migrate paste " + imp.Source + " to import the rest, or run " +
				"/migrate undo " + imp.Source + " to revert."
			finding.Repair = nil
		}
		out = append(out, finding)
	}
	if len(out) == 0 && len(record.Imports) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "All external agent imports completed"})
	}
	return out, nil
}

// Reports imported sources that have changed upstream since the last import.
func (c checks) changed(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	standings, err := c.migrate.Standings(ctx, cfg)
	if err != nil {
		return nil, err
	}
	var out []doctor.Finding
	for _, standing := range standings {
		imp := standing.Import
		switch {
		case standing.Gone != "":
			out = append(out, doctor.Finding{Status: doctor.Note, Text: imp.Title + " source is no longer readable",
				Detail: strs.Full(standing.Gone), Key: imp.Source + ":" + imp.Place})
		case standing.Moved():
			text := imp.Title + " changed upstream since import"
			fix := "Run /migrate again " + imp.Source + " to import upstream changes for untouched items."
			if standing.Edited > 0 {
				fix += " Locally modified items are kept. Run /migrate run " + imp.Source + " --overwrite to replace them with the upstream versions."
			}
			out = append(out, doctor.Finding{Status: doctor.Note, Text: text, Detail: counted(standing), Fix: fix,
				Key: imp.Source + ":" + imp.Place, Repair: c.again(cfg, imp)})
		}
	}
	if len(out) == 0 && len(standings) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "All imported setups are up to date"})
	}
	return out, nil
}

// Formats upstream and local change counts as a human-readable summary.
func counted(s migrate.Standing) string {
	var parts []string
	if s.Changed > 0 {
		parts = append(parts, strs.Number(float64(s.Changed))+" updated upstream")
	}
	if s.Fresh > 0 {
		parts = append(parts, strs.Number(float64(s.Fresh))+" new upstream")
	}
	if s.Edited > 0 {
		parts = append(parts, strs.Number(float64(s.Edited))+" modified in both")
	}
	return strs.And(parts)
}

// Returns a repair function that re-imports imp for the callers MigrateService.Again and /migrate again serve, since /doctor fix runs
// for whoever runs /doctor: one of icebath's own clients on the computer that runs icebath, connected for the whole settings folder
// (server.Here), which re-reading the other app's files needs; never a chat sender (tools.AuthorOf), which can only list imports; and
// only for a sender who may lower a protection (tools.GuardOf) and through CanLower, as importing adds tool servers, scheduled jobs,
// hooks and keys to the profile.
func (c checks) again(cfg *config.Config, imp migrate.Import) func(ctx context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		switch {
		case tools.AuthorOf(ctx) != (tools.Author{}) || !server.Here(ctx):
			return "", errors.New("Re-importing " + imp.Title + " reads its files on the computer that runs icebath, so it is only done " +
				"from an icebath client on that computer, connected for the whole settings folder.")
		case tools.GuardOf(ctx) != "":
			return "", errors.New("Re-importing " + imp.Title + " adds tool servers, scheduled jobs, hooks and keys to the profile, so it " +
				"was not run. " + tools.GuardOf(ctx))
		}
		if err := server.Demand(ctx, server.CanLower, "Re-importing "+imp.Title); err != nil {
			return "", err
		}
		result, err := c.migrate.Again(ctx, cfg, imp.Source, imp.Place, false, nil)
		if err != nil {
			return "", err
		}
		return "Re-imported " + strs.Count(len(result.Outcomes)-result.Failed, "item") + " from " + imp.Title + ".", nil
	}
}
