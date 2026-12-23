package doctor

import (
	"context"
	"maps"
	"path/filepath"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/extensions/places"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type projects struct {
	extensions *extensions.Extensions
}

func (p projects) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "extensions.projects", Title: "Project extensions", Area: doctor.AreaExtensions, Order: 40, Run: p.run}}
}

// Checks approved project extensions for missing folders, overly broad write permissions, pending approvals, and skipped folders.
func (p projects) run(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	host := p.extensions
	if !extensions.ProjectsOn(cfg) {
		return nil, nil
	}
	var out []doctor.Finding
	agreements := host.Agreements(cfg)
	for _, a := range agreements {
		dir, name := a.Dir, a.Name
		if !fsx.IsDir(dir) {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: "Project extension " + name + " has saved approval, but its folder is missing",
				Detail: dir, Key: "gone:" + dir, Fix: "Remove saved approval with Doctor.",
				Repair: func(context.Context) (string, error) {
					return "Removed saved choices for " + name, host.ForgetPlace(cfg, dir)
				}})
			continue
		}
		if who, err := places.Others(dir); err == nil && who != "" && a.On {
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: strs.Capital(who) + " can modify " + name + ", which runs in project sessions",
				Detail: dir, Key: "open:" + dir,
				Fix: "Restrict write permissions to the owner, or disable it with /extensions project off " + name +
					" from a session in the project.",
				Repair: func(context.Context) (string, error) {
					return "Removed write permissions on " + name + " for " + who, security.Unwritable(dir)
				}})
		}
	}
	unasked := host.Unasked(cfg.Profile())
	for _, dir := range slices.Sorted(maps.Keys(unasked)) {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Project extension is awaiting approval", Detail: dir + ": " +
			strs.Line(unasked[dir]), Key: "waits:" + dir,
			Fix: "From a session in that project, approve it with /extensions project allow <name> or disable it with /extensions " +
				"project off <name>."})
	}
	refused := host.RefusedPlaces(cfg.Profile())
	for _, dir := range slices.Sorted(maps.Keys(refused)) {
		finding := doctor.Finding{Status: doctor.Warn, Text: "Project extensions folder was skipped", Key: "refused:" + dir,
			Detail: dir + ": " + strs.Line(refused[dir]), Fix: "Check the reason and fix or move the folder if you own it."}
		// Either the extension folder or its parent directory may be writable by others.
		var open []string
		for _, folder := range []string{filepath.Dir(dir), dir} {
			if who, err := places.Others(folder); err == nil && who != "" {
				open = append(open, folder)
			}
		}
		if len(open) > 0 {
			finding.Fix = "Restrict write permissions on " + strs.And(open) + " to the owner if you own it."
			finding.Repair = func(context.Context) (string, error) {
				for _, folder := range open {
					if err := security.Unwritable(folder); err != nil {
						return "", err
					}
				}
				return "Restricted " + strs.And(open) + " permissions to owner", nil
			}
		}
		out = append(out, finding)
	}
	if len(agreements) > 0 && len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "All approved project extensions are unchanged",
			Key: "fine"})
	}
	return out, nil
}
