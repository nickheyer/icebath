package security

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/extensions/places"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type projects struct {
	extensions *extensions.Extensions
}

func (p projects) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "extensions.projects", Title: "Extensions projects keep", Run: p.run}}
}

// Each extension of a project the person allowed to run, with where: code a repository carries runs in the sessions working there; held
// as high where others can change its folder, so they could put code of their own in its place
func (p projects) run(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	host := p.extensions
	var out []security.Finding
	for _, a := range host.Agreements(cfg) {
		if !a.On {
			continue
		}
		dir, name := a.Dir, a.Name
		about := "The project at " + a.Root + " keeps it in " + dir + ", and it runs in the sessions working there for the files you allowed."
		if m, err := extensions.ReadManifest(dir); err == nil {
			about += " " + strings.Join(host.Allows(m), " ")
		}
		turnOff := func(context.Context) (string, error) {
			if err := host.TurnPlace(cfg, dir, false); err != nil {
				return "", err
			}
			return "The extension " + name + " of the project at " + a.Root + " is off.", nil
		}
		finding := security.Finding{Key: "allowed:" + dir, Severity: security.Low, Title: "The extension " + name + " of a project runs in " +
			"its sessions", About: about, Fix: "Turn it off or forget it in /extensions projects unless you trust the project.",
			Repairs: "Turns the extension " + name + " of the project off.", Repair: turnOff}
		if who, err := places.Others(dir); err == nil && who != "" {
			finding.Key, finding.Severity = "open:"+dir, security.High
			finding.Title = strs.Capital(who) + " can change the extension " + name + " of a project you allowed"
			finding.About = about + " " + strs.Capital(who) + " can put code of their own in its folder, which then runs as you."
			finding.Fix = "Take the right to change " + dir + " from them, or turn the extension off in /extensions projects."
			finding.Repairs = "Takes the right to change the folder from everyone but its owner."
			finding.Repair = func(context.Context) (string, error) {
				return "Only the owner of " + dir + " changes it now.", security.Unwritable(dir)
			}
		}
		out = append(out, finding)
	}
	return out, nil
}
