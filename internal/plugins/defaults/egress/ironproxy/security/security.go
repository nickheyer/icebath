package security

import (
	"context"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	proxyconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/egress/ironproxy/config"
	"github.com/nickheyer/icebath/v2/internal/security"
)

type checks struct{}

// What lets the key proxy of the sandboxes hold less than it seems to: sandboxes that start without it, sites it lets them reach anywhere,
// and the private networks it no longer keeps them from
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "proxy.guard", Title: "The key proxy of sandboxes", Run: guard}}
}

func guard(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !cfg.GetBool(proxyconfig.Enabled) {
		return nil, nil
	}
	var out []security.Finding
	if !cfg.GetBool(proxyconfig.Enforce) {
		out = append(out, security.Finding{Key: "required", Severity: security.Low,
			Title: "A sandbox starts without the key proxy when it is not ready",
			About: "Required of the key proxy is off, so a Docker sandbox whose proxy did not come up starts anyway, holding the keys the " +
				"proxy was there to keep out of it.",
			Fix: "Turn Required on in the settings of the key proxy.", Repairs: "Turns Required on.",
			Repair: func(context.Context) (string, error) {
				if err := cfg.Set(proxyconfig.Enforce, true); err != nil {
					return "", err
				}
				return "A Docker sandbox waits for the key proxy now.", nil
			}})
	}
	sites := cfg.GetStringSlice(proxyconfig.ExtraHosts)
	if slices.ContainsFunc(sites, func(site string) bool { return strings.Trim(strings.TrimSpace(site), "*.") == "" }) {
		out = append(out, security.Finding{Key: "sites", Severity: security.Medium, Title: "The key proxy lets sandboxes reach any site",
			About: "Sites of the key proxy holds a star, so a command in a sandbox sends what it reads, and the keys the proxy puts in, " +
				"to any site at all.",
			Fix:     "List the sites the sandboxes need by name in Sites of the key proxy, then set the proxy up again.",
			Repairs: "Takes the star out of Sites. Set the proxy up again for it to take hold.",
			Repair: func(context.Context) (string, error) {
				kept := slices.DeleteFunc(slices.Clone(sites), func(site string) bool { return strings.Trim(strings.TrimSpace(site), "*.") == "" })
				if err := cfg.Set(proxyconfig.ExtraHosts, kept); err != nil {
					return "", err
				}
				return "Sites holds no star now. Set the key proxy up again in /egress.", nil
			}})
	}
	_, setting, _ := cfg.Setting(proxyconfig.DenyCIDRs)
	if source, _ := cfg.Source(setting); source == config.FromFile && len(cfg.GetStringSlice(proxyconfig.DenyCIDRs)) == 0 {
		out = append(out, security.Finding{Key: "private", Severity: security.Medium,
			Title: "The key proxy lets sandboxes reach your private network",
			About: "Blocked of the key proxy is saved empty, which replaces the private ranges it keeps sandboxes from, so a command in one " +
				"reaches the services of your network and of this computer.",
			Fix:     "Clear Blocked in the settings of the key proxy so the private ranges hold again, then set the proxy up again.",
			Repairs: "Clears Blocked, so the private ranges hold again once the proxy is set up again.",
			Repair: func(context.Context) (string, error) {
				if err := cfg.Set(proxyconfig.DenyCIDRs, nil); err != nil {
					return "", err
				}
				return "Blocked holds the private ranges again. Set the key proxy up again in /egress.", nil
			}})
	}
	return out, nil
}
