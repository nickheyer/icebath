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
		{Name: "monitoring.cleartext", Title: "Where monitoring sends", Global: true, Run: c.cleartext},
		{Name: "monitoring.scrape", Title: "Who reads the measures", Global: true, Run: c.scrape},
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
		finding := security.Finding{Key: signal, Severity: security.Low, Title: "Monitoring sends the " + signal + " to another computer unencrypted",
			About: "What icebath measures of itself crosses the network where others on it can read how busy the agent is and when it " +
				"runs.", Fix: "Give the collector an address of https in /settings monitoring, or reach it through a tunnel."}
		if len(target.Headers) > 0 {
			finding.Severity = security.High
			finding.About = "The headers of the requests, which carry the key of the collector, cross the network unencrypted, where others " +
				"on it can read them and send to the collector as you, and they can read how busy the agent is."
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
	return []security.Finding{{Severity: security.Medium, Title: "The measures are served to every computer that reaches the server",
		About: "Anyone who reaches the server reads how busy the agent is, which chat apps and jobs it runs and when, with no token.",
		Fix:   "Set Who may read to With the token in /settings monitoring.", Repairs: "Sets Who may read to With the token.",
		Repair: func(context.Context) (string, error) {
			if err := root.Set(monitoringconfig.Access, monitoringconfig.Token); err != nil {
				return "", err
			}
			return "The measures are served to whoever gives the token now. Copy it in /monitoring.", nil
		}}}, nil
}
