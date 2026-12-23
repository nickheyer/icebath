package doctor

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type packs struct {
	extensions *extensions.Extensions
}

func (p packs) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "extensions.packs", Title: "Extension packs", Area: doctor.AreaExtensions, Order: 34, Run: p.run}}
}

// Reports installed extension packs with missing items. Reinstalling requires confirmation, so Doctor does not repair it automatically.
func (p packs) run(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	records := p.extensions.Packs(cfg)
	var out []doctor.Finding
	for _, record := range records {
		gaps := p.extensions.PackGaps(cfg, record)
		if len(gaps) == 0 {
			continue
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Pack " + record.Name + " is missing " + strs.Count(len(gaps), "item"),
			Detail: strs.Line(strings.Join(gaps, " ")), Key: "lacks:" + record.Name,
			Fix: "Install the pack again with /extensions pack install " + record.Source + ". Items already there stay, and missing items " +
				"install."})
	}
	if len(records) > 0 && len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "All items in " + strs.Count(len(records), "pack") + " are installed",
			Key: "whole"})
	}
	return out, nil
}
