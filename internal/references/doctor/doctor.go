package doctor

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/references"
	referencesconfig "github.com/lotekrelay/icebath/v2/internal/references/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	references *references.References
}

func Register(host *doctor.Doctor, rf *references.References) {
	host.Register(checks{references: rf})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "references.prefixes", Title: "References", Area: doctor.AreaTools, Order: 80, Run: c.prefixes},
	}
}

// prefixes reports conflicting or unavailable reference prefixes.
func (c checks) prefixes(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !cfg.GetBool(referencesconfig.Enabled) {
		return nil, nil
	}
	var out []doctor.Finding
	for _, why := range c.references.Conflicts(cfg) {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "A plugin reference prefix was ignored", Detail: why,
			Fix: "Disable one of the conflicting extensions or plugins, or ask its author for a unique prefix.", Key: why})
	}
	known := c.references.Known(cfg)
	for _, prefix := range known {
		if prefix.Lacks == nil {
			continue
		}
		if lacks := prefix.Lacks(cfg); lacks != "" {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: prefix.Written() + " is unavailable on this machine",
				Fix: strs.Full(lacks), Key: "lacks:" + prefix.Name})
		}
	}
	if len(out) > 0 {
		return out, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "All configured reference prefixes are available",
		Detail: strs.Count(len(known), "prefix")}}, nil
}
