package security

import (
	"context"
	"net/url"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/security"
	updatesconfig "github.com/lotekrelay/icebath/v2/internal/update/config"
)

// Register adds update security checks (binary and directory permissions are checked by system.program).
func Register(host *security.Security) {
	host.Register(security.Checks{
		{Name: "update.source", Title: "Update sources", Global: true, Run: source},
		{Name: "update.signatures", Title: "Release signatures", Global: true, Run: signatures},
	})
}

// source checks whether the update repository or channel archive uses unencrypted HTTP.
func source(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var findings []security.Finding
	for _, s := range []struct{ key, title string }{{updatesconfig.Repository, "Repository"}, {updatesconfig.Archive, "Channel archive"}} {
		address := strings.TrimSpace(cfg.GetString(s.key))
		if !security.Cleartext(address) {
			continue
		}
		host := address
		if u, err := url.Parse(address); err == nil {
			host = u.Host
		}
		findings = append(findings, security.Finding{Key: s.key, Severity: security.High,
			Title: s.title + " uses plain HTTP",
			About: "Anyone on the network path to " + host + " can tamper with update downloads.",
			Fix:   "Set " + s.title + " in /update to an HTTPS URL.", Repairs: "Restores the default HTTPS URL.",
			Repair: func(context.Context) (string, error) {
				if err := cfg.Set(s.key, nil); err != nil {
					return "", err
				}
				return "Restored " + s.title + " to the default HTTPS URL.", nil
			}})
	}
	return findings, nil
}

// signatures checks whether this build includes a release signing key. A keyed build passes before the installation is inspected.
func signatures(ctx context.Context, _ *config.Config) ([]security.Finding, error) {
	if install.Keyed() {
		return nil, nil
	}
	in := install.Of(ctx, install.Program())
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if in.Steward != "" || in.Method == install.Pinned || in.Method == install.Checkout {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "Updates are not signature-verified",
		About: "This build is missing a release signing key, so updates rely only on GitHub release digests.",
		Fix:   "Use the install script to install an icebath release that includes the release signing key, then update from it."}}, nil
}
