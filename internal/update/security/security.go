package security

import (
	"context"
	"net/url"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/security"
	updatesconfig "github.com/nickheyer/icebath/v2/internal/update/config"
)

// The checks of what updating can make unsafe; who may change the program and its folder is the audit's own system.program
func Register(host *security.Security) {
	host.Register(security.Checks{
		{Name: "update.source", Title: "Where updates come from", Global: true, Run: source},
		{Name: "update.signatures", Title: "Signatures of releases", Global: true, Run: signatures},
	})
}

// Whether the repository or the channel archive is reached unencrypted, where anyone on the way could hand over another program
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
			Title: s.title + " of updates is reached over plain http",
			About: "Anyone between this computer and " + host + " can hand icebath another program as an update, which then runs as you.",
			Fix:   "Set " + s.title + " in /update to an https address.", Repairs: "Puts the default address back.",
			Repair: func(context.Context) (string, error) {
				if err := cfg.Set(s.key, nil); err != nil {
					return "", err
				}
				return s.title + " of updates is the default https address again.", nil
			}})
	}
	return findings, nil
}

// Whether this build can check the signature of a release, else a release is trusted by its digests alone
func signatures(context.Context, *config.Config) ([]security.Finding, error) {
	in := install.Current()
	if install.Keyed() || in.Steward != "" || in.Method == install.Pinned || in.Method == install.Checkout {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "Releases are taken without a signature to check",
		About: "This build carries no key to check the signature of a release with, so an update trusts the digests GitHub serves beside " +
			"it: someone who could publish a release of the repository could hand icebath another program.",
		Fix: "Install a release of icebath that carries the key of its releases with the install script, then update from it."}}, nil
}
