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
		{Name: "curator.snapshots", Title: "Skill snapshots", Area: doctor.AreaExtensions, Order: 23, Run: c.snapshots},
	}
}

// snapshots checks skill snapshots for unreadable folders and leftover backup copies from failed restores.
func (c checks) snapshots(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	store := c.skills.Scope(cfg, "").Snapshots()
	unrestored, broken, err := store.Strays()
	if err != nil {
		return []doctor.Finding{{Status: doctor.Warn, Text: "Skill snapshots cannot be read", Detail: doctor.Said(err),
			Key: "read", Fix: "Check folder " + store.Dir + " and its permissions."}}, nil
	}
	var out []doctor.Finding
	if len(unrestored) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Key: "unrestored",
			Text:   "Snapshot restore left " + strs.Count(len(unrestored), "backup copy") + " behind",
			Detail: strings.Join(unrestored, "\n"),
			Fix:    "Move any needed files into the skills folder, then delete the backup copy. No other copy exists."})
	}
	if len(broken) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Key: "broken",
			Text:   "Unreadable skill snapshot folders cannot be restored: " + strs.Count(len(broken), "folder"),
			Detail: strings.Join(broken, "\n"), Fix: "Delete those folders."})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Skill snapshots are intact"})
	}
	return out, nil
}
