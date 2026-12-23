package security

import (
	"context"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	proxyconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/egress/ironproxy/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
)

type checks struct{}

// Register adds security checks for Docker sandbox key proxy settings.
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "proxy.guard", Title: "Sandbox key proxy", Run: guard}}
}

func guard(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !cfg.GetBool(proxyconfig.Enabled) {
		return nil, nil
	}
	var out []security.Finding
	if !cfg.GetBool(proxyconfig.Enforce) {
		out = append(out, security.Finding{Key: "required", Severity: security.Low,
			Title: "Sandboxes can start without the key proxy when it is not ready",
			About: "Required is disabled in key proxy settings, so Docker sandboxes can start without the proxy and expose your real API keys.",
			Fix:   "Turn on Required with /settings proxy.enforce_on_docker.", Repairs: "Enables Required.",
			Repair: func(context.Context) (string, error) {
				if err := cfg.Set(proxyconfig.Enforce, true); err != nil {
					return "", err
				}
				return "Docker sandboxes will wait for the key proxy.", nil
			}})
	}
	sites := cfg.GetStringSlice(proxyconfig.ExtraHosts)
	if slices.ContainsFunc(sites, func(site string) bool { return strings.Trim(strings.TrimSpace(site), "*.") == "" }) {
		out = append(out, security.Finding{Key: "sites", Severity: security.Medium, Title: "Key proxy allows sandboxes to reach any site",
			About:   "Sites in key proxy settings contains a wildcard, allowing sandbox commands to send data and injected keys to any host.",
			Fix:     "List only required hosts with /settings proxy.extra_allowed_hosts, then run /egress setup.",
			Repairs: "Removes wildcards from Sites. Run /egress setup to apply.",
			Repair: func(context.Context) (string, error) {
				kept := slices.DeleteFunc(slices.Clone(sites), func(site string) bool { return strings.Trim(strings.TrimSpace(site), "*.") == "" })
				if err := cfg.Set(proxyconfig.ExtraHosts, kept); err != nil {
					return "", err
				}
				return "Wildcards removed from Sites. Run /egress setup to apply them.", nil
			}})
	}
	_, setting, _ := cfg.Setting(proxyconfig.DenyCIDRs)
	if source, _ := cfg.Source(setting); source == config.FromFile && len(cfg.GetStringSlice(proxyconfig.DenyCIDRs)) == 0 {
		out = append(out, security.Finding{Key: "private", Severity: security.Medium,
			Title:   "Key proxy allows sandboxes to reach private networks",
			About:   "Blocked networks is explicitly empty, overriding default private network blocks and exposing local and host services to sandboxes.",
			Fix:     "Reset Blocked networks with /settings proxy.upstream_deny_cidrs to restore default blocks, then run /egress setup.",
			Repairs: "Clears Blocked networks so default private network blocks apply after /egress setup.",
			Repair: func(context.Context) (string, error) {
				if err := cfg.Set(proxyconfig.DenyCIDRs, nil); err != nil {
					return "", err
				}
				return "Default private network blocks restored to Blocked networks. Run /egress setup to apply them.", nil
			}})
	}
	return out, nil
}
