package doctor

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type packs struct {
	extensions *extensions.Extensions
}

func (p packs) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "extensions.packs", Title: "Packs of extensions", Area: doctor.AreaExtensions, Order: 34, Run: p.run}}
}

// Each pack the profile installed that lacks a part: what failed as it last installed, or an extension of it the profile no longer has.
// Installing it again finishes it, which asks the person's word, so the doctor does not
func (p packs) run(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	records := p.extensions.Packs(cfg)
	var out []doctor.Finding
	for _, record := range records {
		gaps := p.extensions.PackGaps(cfg, record)
		if len(gaps) == 0 {
			continue
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The pack " + record.Name + " lacks " + strs.Count(len(gaps), "part"),
			Detail: strs.Line(strings.Join(gaps, " ")), Key: "lacks:" + record.Name,
			Fix: "Install it again from " + record.Source + " in /extensions pack install: what is there stays, and the rest goes in."})
	}
	if len(records) > 0 && len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Every part of " + strs.Count(len(records), "pack") + " is installed",
			Key: "whole"})
	}
	return out, nil
}
