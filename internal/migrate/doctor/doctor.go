package doctor

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	migrate *migrate.Migrate
}

// Whether an import into the profile was cut short, and whether a setup it brought in changed at its source since
func Register(host *doctor.Doctor, mg *migrate.Migrate) {
	host.Register(checks{migrate: mg})
}

// Longest a look at every source brought in may take, each read again
const long = 2 * time.Minute

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "migrate.unfinished", Title: "Imports of other agents", Area: doctor.AreaSettings, Order: 60, Run: c.unfinished},
		{Name: "migrate.changed", Title: "Setups brought in", Area: doctor.AreaSettings, Order: 61, Limit: long, Run: c.changed},
	}
}

// Imports that were cut short while their things were taken in: what came stands, what did not is owed, which Repair brings in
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
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The import of " + imp.Title + " was cut short",
			Detail: strs.Count(landed, "thing") + " came in, " + imp.At.Local().Format(time.DateTime),
			Fix:    "/migrate again " + imp.Source + " brings in the rest; /migrate undo " + imp.Source + " takes back what came.",
			Key:    imp.ID, Repair: c.again(cfg, imp)})
	}
	if len(out) == 0 && len(record.Imports) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Every import of other agents finished"})
	}
	return out, nil
}

// Setups brought in that changed at their source since, which Repair brings in again as the person asked of them then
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
			out = append(out, doctor.Finding{Status: doctor.Note, Text: imp.Title + " can't be read again where it was brought in from",
				Detail: strs.Full(standing.Gone), Key: imp.Source + ":" + imp.Place})
		case standing.Moved():
			text := imp.Title + " changed since it was brought in"
			fix := "/migrate again " + imp.Source + " brings in what changed there and is untouched here."
			if standing.Edited > 0 {
				fix += " What changed here too stays as it is; the Migrate page settles it."
			}
			out = append(out, doctor.Finding{Status: doctor.Note, Text: text, Detail: counted(standing), Fix: fix,
				Key: imp.Source + ":" + imp.Place, Repair: c.again(cfg, imp)})
		}
	}
	if len(out) == 0 && len(standings) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Every setup brought in is as it was"})
	}
	return out, nil
}

// What changed at a source since, in words
func counted(s migrate.Standing) string {
	var parts []string
	if s.Changed > 0 {
		parts = append(parts, strs.Number(float64(s.Changed))+" changed there")
	}
	if s.Fresh > 0 {
		parts = append(parts, strs.Number(float64(s.Fresh))+" new there")
	}
	if s.Edited > 0 {
		parts = append(parts, strs.Number(float64(s.Edited))+" changed here too")
	}
	return strs.And(parts)
}

// Brings in again the source and place of the import
func (c checks) again(cfg *config.Config, imp migrate.Import) func(ctx context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		result, err := c.migrate.Again(ctx, cfg, imp.Source, imp.Place, false, nil)
		if err != nil {
			return "", err
		}
		return "Brought in " + strs.Count(len(result.Outcomes)-result.Failed, "thing") + " of " + imp.Title + " again.", nil
	}
}
