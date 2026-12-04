package security

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	monitoringconfig "github.com/nickheyer/icebath/v2/internal/monitoring/config"
	"github.com/nickheyer/icebath/v2/internal/security"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

type checks struct {
	monitoring *monitoring.Monitoring
}

// What can make monitoring unsafe: an export to another computer that goes unencrypted, and the measures served to anyone who reaches a
// server other computers reach
func Register(host *security.Security, mo *monitoring.Monitoring) {
	host.Register(checks{monitoring: mo})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "monitoring.cleartext", Title: "Monitoring transport", Global: true, Run: c.cleartext},
		{Name: "monitoring.scrape", Title: "Metrics access", Global: true, Run: c.scrape},
	}
}

// Whether the export goes to another computer unencrypted: over HTTP to an address of another computer, or over gRPC without TLS; worse
// when its requests carry headers, which hold the keys of the collector
func (c checks) cleartext(context.Context, *config.Config) ([]security.Finding, error) {
	plan := c.monitoring.Plan()
	if !plan.On {
		return nil, nil
	}
	var findings []security.Finding
	for _, signal := range monitoring.Signals {
		target := plan.Targets[signal]
		plain := security.Cleartext(target.Address)
		if target.Protocol == monitoringconfig.GRPC {
			host := target.Address
			if i := strings.LastIndex(host, ":"); i > 0 {
				host = host[:i]
			}
			plain = target.Plain && !httpx.Loopback(strings.Trim(host, "[]"))
		}
		if !plain {
			continue
		}
		finding := security.Finding{Key: signal, Severity: security.Low, Title: "Monitoring sends " + signal + " over an unencrypted connection",
			About: "Unencrypted telemetry exposes agent activity to anyone who can intercept network traffic.", Fix: "Use HTTPS for the collector in /settings monitoring, or connect through a secure tunnel."}
		if len(target.Headers) > 0 {
			finding.Severity = security.High
			finding.About = "Unencrypted requests expose the collector key and agent activity. Anyone who intercepts the key can submit data as you."
		}
		findings = append(findings, finding)
	}
	return findings, nil
}

// Whether the measures are served to anyone who reaches a server that other computers reach
func (c checks) scrape(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	root := c.monitoring.Config()
	if !root.GetBool(monitoringconfig.Scrape) || root.GetString(monitoringconfig.Access) != monitoringconfig.Open ||
		!security.Listening(cfg.GetString(serverconfig.Address)) {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "Metrics are publicly accessible",
		About: "Anyone who can reach the server can read agent activity, chat app and job metrics without a token.",
		Fix:   "Set Access to Token required in /settings monitoring.", Repairs: "Sets metrics Access to Token required.",
		Repair: func(context.Context) (string, error) {
			if err := root.Set(monitoringconfig.Access, monitoringconfig.Token); err != nil {
				return "", err
			}
			return "Metrics now require a token. Copy it from /monitoring.", nil
		}}}, nil
}
