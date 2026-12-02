package doctor

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	skills *skills.Registry
}

func Register(registry *doctor.Registry, registered *skills.Registry) {
	registry.Register(checks{skills: registered})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "curator.snapshots", Title: "Snapshots of the skills", Area: doctor.AreaExtensions, Order: 23, Run: c.snapshots},
	}
}

// Whether the snapshots of the skills read whole: copies failed restores kept of what they could not put back, the only ones there are,
// and folders named as snapshots that do not read as one
func (c checks) snapshots(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	store := c.skills.Scope(cfg, "").Snapshots()
	unrestored, broken, err := store.Strays()
	if err != nil {
		return []doctor.Finding{{Status: doctor.Warn, Text: "The snapshots of the skills can't be read", Detail: doctor.Said(err),
			Key: "read", Fix: "Check the folder " + store.Dir + " and its permissions."}}, nil
	}
	var out []doctor.Finding
	if len(unrestored) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Key: "unrestored",
			Text:   "Putting back a snapshot left " + strs.Count(len(unrestored), "copy") + " of what it could not put back",
			Detail: strings.Join(unrestored, "\n"),
			Fix:    "Move what you need of it into the skills folder, then delete the copy. It is the only one there is."})
	}
	if len(broken) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Key: "broken",
			Text:   "Snapshots of the skills that can't be read, so nothing puts them back: " + strs.Count(len(broken), "folder"),
			Detail: strings.Join(broken, "\n"), Fix: "Delete those folders."})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "The snapshots of the skills read whole"})
	}
	return out, nil
}
