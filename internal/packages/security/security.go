package security

import (
	"context"
	"fmt"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	packagesserver "github.com/lotekrelay/icebath/v2/internal/packages/server"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type checks struct {
	packages *packages.Packages
}

// Register adds package security checks and vulnerability component reporting.
func Register(host *security.Security, manager *packages.Packages) {
	host.Register(checks{packages: manager})
}

// Checks returns the check of the shared program store.
func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "packages.store", Title: "Installed programs", Global: true, Run: c.store}}
}

// Components reports installed package dependencies for vulnerability auditing.
func (c checks) Components(_ context.Context, cfg *config.Config) ([]security.Component, error) {
	found, err := c.packages.Dependencies(cfg)
	var out []security.Component
	for _, d := range found {
		component := security.Component{Ecosystem: d.Ecosystem, Name: d.Name, Version: d.Version, Source: d.Of, Global: d.Shared}
		names, what, slash := []string{d.Update}, d.Of, "/programs update "+d.Update
		if d.Update == "" {
			names, what, slash = nil, "all managed packages and profile Node packages", "/programs update"
		}
		component.Fix = "Update " + what + " with " + slash + "."
		component.Slash = slash
		component.Repairs = "Updates " + what + " to the newest versions."
		// An update moves pins that every profile on this computer uses, so a connection held to one profile is refused this repair, like
		// PackageService.Update.
		component.Repair = packagesserver.HeldWide(func(ctx context.Context) (string, error) {
			if ok, err := c.packages.Update(ctx, cfg, names, nil); err != nil || !ok {
				if err == nil {
					err = fmt.Errorf("Updating %s did not finish. /programs history says why.", what)
				}
				return "", err
			}
			return "Updated " + what + ".", nil
		})
		out = append(out, component)
	}
	return out, err
}

// store checks whether other local users can modify the shared program store or its parent directories.
func (c checks) store(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	root := c.packages.Fetched()[0]
	var out []security.Finding
	reach, err := security.Others(root)
	if err != nil {
		return nil, err
	}
	if reach.Write {
		out = append(out, security.Finding{Key: "open", Severity: security.High, Title: "Other users can modify installed programs",
			About: fmt.Sprintf("%s can write to %s, which stores programs icebath runs as your user.", reach.Subject(), root),
			Fix:   "Restrict write access on " + root + " to your user.", Repairs: "Removes write access on " + root + " for other users.",
			Repair: func(context.Context) (string, error) {
				if err := security.Unwritable(root); err != nil {
					return "", err
				}
				return "Restricted write access on " + root + " to your user.", nil
			}})
	}
	above, err := security.Replaceable(root)
	if err != nil {
		return nil, err
	}
	// Permissions on the icebath directory are checked separately.
	if above != "" && !fsx.Within(fsx.Resolved(above), fsx.Resolved(cfg.Dir())) {
		finding := security.Finding{Key: "above", Severity: security.High, Title: "Other users can replace the icebath program store",
			About: fmt.Sprintf("Other users can modify %s, which contains %s, allowing them to replace icebath-managed programs.",
				above, root),
			Fix: "Restrict write access on " + above + " to your user, or relocate it with ICEBATH_RUNTIME_DIR."}
		if security.Owned(above) {
			finding.Repairs = "Removes write access on " + above + " for other users."
			finding.Repair = func(context.Context) (string, error) {
				if err := security.Unwritable(above); err != nil {
					return "", err
				}
				return "Restricted write access on " + above + " to your user.", nil
			}
		}
		out = append(out, finding)
	}
	return out, nil
}
