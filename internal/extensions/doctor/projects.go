package doctor

import (
	"context"
	"maps"
	"path/filepath"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/extensions/places"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type projects struct {
	extensions *extensions.Extensions
}

func (p projects) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "extensions.projects", Title: "Extensions of projects", Area: doctor.AreaExtensions, Order: 40, Run: p.run}}
}

// The extensions projects keep, as the profile's sessions met them: one allowed to run whose folder others can change now, which the repair
// closes to them; what was said of one whose folder is gone, which the repair forgets; one that waits for the person's word that a run
// nobody watches could not ask; a folder of extensions left out, with why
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
			out = append(out, doctor.Finding{Status: doctor.Note, Text: "What you said of " + name + " of a project is kept, and its folder is gone",
				Detail: dir, Key: "gone:" + dir, Fix: "Let the doctor forget it.",
				Repair: func(context.Context) (string, error) {
					return "Forgot what you said of " + name, host.ForgetPlace(cfg, dir)
				}})
			continue
		}
		if who, err := places.Others(dir); err == nil && who != "" && a.On {
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: strs.Capital(who) + " can change " + name + ", which runs in the sessions " +
				"of its project", Detail: dir, Key: "open:" + dir,
				Fix: "Let the doctor take the right to change it from them, or turn it off in /extensions projects.",
				Repair: func(context.Context) (string, error) {
					return "Took the right to change " + name + " from " + who, security.Unwritable(dir)
				}})
		}
	}
	unasked := host.Unasked(cfg.Profile())
	for _, dir := range slices.Sorted(maps.Keys(unasked)) {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "An extension of a project waits for your word", Detail: dir + ": " +
			strs.Line(unasked[dir]), Key: "waits:" + dir,
			Fix: "Allow it, or keep it off, in /extensions projects from a window working in its project."})
	}
	refused := host.RefusedPlaces(cfg.Profile())
	for _, dir := range slices.Sorted(maps.Keys(refused)) {
		finding := doctor.Finding{Status: doctor.Warn, Text: "A folder of extensions of a project was left out", Key: "refused:" + dir,
			Detail: dir + ": " + strs.Line(refused[dir]), Fix: "Read why, and move or fix the folder if it is yours."}
		// The folder others can change is the one left out or the one holding it, as the finding of the folders says
		var open []string
		for _, folder := range []string{filepath.Dir(dir), dir} {
			if who, err := places.Others(folder); err == nil && who != "" {
				open = append(open, folder)
			}
		}
		if len(open) > 0 {
			finding.Fix = "Let the doctor take the right to change " + strs.And(open) + " from everyone but the owner if it is yours."
			finding.Repair = func(context.Context) (string, error) {
				for _, folder := range open {
					if err := security.Unwritable(folder); err != nil {
						return "", err
					}
				}
				return "Only the owner changes " + strs.And(open) + " now", nil
			}
		}
		out = append(out, finding)
	}
	if len(agreements) > 0 && len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Every extension of a project you allowed is where you allowed it",
			Key: "fine"})
	}
	return out, nil
}
