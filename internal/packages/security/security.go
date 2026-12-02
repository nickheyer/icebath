package security

import (
	"context"
	"fmt"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type checks struct {
	packages *packages.Packages
}

// What the package manager installed: the packages it holds, which the audit asks OSV about, and the store of programs others could change
func Register(host *security.Security, manager *packages.Packages) {
	host.Register(checks{packages: manager})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "packages.store", Title: "Programs icebath installed", Global: true, Run: c.store}}
}

// Every package of the programs, the Python sets and environments and the Node folders the package manager installed for the profile, each
// put right by an update of what holds it
func (c checks) Components(_ context.Context, cfg *config.Config) ([]security.Component, error) {
	found, err := c.packages.Dependencies(cfg)
	var out []security.Component
	for _, d := range found {
		component := security.Component{Ecosystem: d.Ecosystem, Name: d.Name, Version: d.Version, Source: d.Of, Global: d.Shared}
		names, what := []string{d.Update}, d.Of
		if d.Update == "" {
			names, what = nil, "everything the package manager installed, the Node packages of the profile's features among it"
		}
		component.Fix = "Update " + what + " in /programs."
		component.Repairs = "Updates " + what + " to the newest versions."
		component.Repair = func(ctx context.Context) (string, error) {
			if ok, err := c.packages.Update(ctx, cfg, names, nil); err != nil || !ok {
				if err == nil {
					err = fmt.Errorf("The update of %s did not finish. Its steps are in the history of /programs.", what)
				}
				return "", err
			}
			return "Updated " + what + ".", nil
		}
		out = append(out, component)
	}
	return out, err
}

// Whether others can change the store of the programs icebath installed, or put another in its place: a program changed there runs as you
// the next time a feature starts it
func (c checks) store(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	root := c.packages.Fetched()[0]
	var out []security.Finding
	reach, err := security.Others(root)
	if err != nil {
		return nil, err
	}
	if reach.Write {
		out = append(out, security.Finding{Key: "open", Severity: security.High, Title: "Others can change the programs icebath installed",
			About: fmt.Sprintf("%s may change %s, where the programs icebath runs for its features are kept, so they can swap one for "+
				"their own, which then runs as you.", reach.Subject(), root),
			Fix: "Let only you change " + root + ".", Repairs: "Takes the right to change " + root + " away from everyone but you.",
			Repair: func(context.Context) (string, error) {
				if err := security.Unwritable(root); err != nil {
					return "", err
				}
				return "Only you may change " + root + " now.", nil
			}})
	}
	above, err := security.Replaceable(root)
	if err != nil {
		return nil, err
	}
	// A folder of icebath's own that others may change is told by the check of the icebath folder
	if above != "" && !fsx.Within(fsx.Resolved(above), fsx.Resolved(cfg.Dir())) {
		finding := security.Finding{Key: "above", Severity: security.High, Title: "Others can put another store of programs in place of icebath's",
			About: fmt.Sprintf("Others may change what is in %s, which holds %s, so they can swap the programs icebath runs for their own.",
				above, root),
			Fix: "Let only you change what is in " + above + ", or keep the programs elsewhere with ICEBATH_RUNTIME_DIR."}
		if security.Owned(above) {
			finding.Repairs = "Takes the right to change what is in " + above + " away from everyone but you."
			finding.Repair = func(context.Context) (string, error) {
				if err := security.Unwritable(above); err != nil {
					return "", err
				}
				return "Only you may change what is in " + above + " now.", nil
			}
		}
		out = append(out, finding)
	}
	return out, nil
}
