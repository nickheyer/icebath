package security

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/extensions/places"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type projects struct {
	extensions *extensions.Extensions
}

func (p projects) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "extensions.projects", Title: "Project extensions", Run: p.run}}
}

// run reports approved project extensions; world- or group-writable extension directories are flagged as high severity.
func (p projects) run(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	host := p.extensions
	var out []security.Finding
	for _, a := range host.Agreements(cfg) {
		if !a.On {
			continue
		}
		dir, name := a.Dir, a.Name
		about := "Located at " + dir + " for project " + a.Root + "; runs in matching sessions for the approved files."
		if m, err := extensions.ReadManifest(dir); err == nil {
			about += " " + strings.Join(host.Allows(m), " ")
		}
		turnOff := func(context.Context) (string, error) {
			if err := host.TurnPlace(cfg, dir, false); err != nil {
				return "", err
			}
			return "Disabled project extension " + name + " for " + a.Root + ".", nil
		}
		finding := security.Finding{Key: "allowed:" + dir, Severity: security.Low, Title: "Project extension " + name + " runs in project sessions",
			About: about, Fix: "Unless you trust the project, disable it with /extensions project off " + name + " from a session in the " +
				"project, or remove its folder.",
			Repairs: "Disables project extension " + name + ".", Repair: turnOff}
		if who, err := places.Others(dir); err == nil && who != "" {
			finding.Key, finding.Severity = "open:"+dir, security.High
			finding.Title = strs.Capital(who) + " can modify approved project extension " + name
			finding.About = about + " " + strs.Capital(who) + " can add untrusted code to this directory, which runs with your permissions."
			finding.Fix = "Restrict write permissions on " + dir + ", or disable the extension with /extensions project off " + name +
				" from a session in the project."
			finding.Repairs = "Restricts directory write permissions to the owner."
			finding.Repair = func(context.Context) (string, error) {
				return "Restricted " + dir + " to owner-only write permissions.", security.Unwritable(dir)
			}
		}
		out = append(out, finding)
	}
	return out, nil
}
