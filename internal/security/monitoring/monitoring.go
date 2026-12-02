package monitoring

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/security"
)

// Severities of a finding, as the label names them
var severities = []string{security.Unknown.String(), security.Low.String(), security.Medium.String(), security.High.String(),
	security.Critical.String()}

type measures struct {
	config   *config.Config
	security *security.Security
}

// What the security audit measures: the findings that stand on each profile by how serious they are, and how long ago it last ran there
func Register(host *monitoring.Monitoring, cfg *config.Config, au *security.Security) {
	host.Register(measures{config: cfg, security: au})
}

// The last audit of every profile audited, read once for every measure of a collection
func (m measures) reports(ctx context.Context) []security.Report {
	return monitoring.Shared(ctx, "security.reports", func() []security.Report {
		names, err := profile.Names(m.config)
		if err != nil {
			return nil
		}
		var out []security.Report
		for _, name := range names {
			if report, ok := m.security.Last(m.config.In(name)); ok {
				report.Profile = name
				out = append(out, report)
			}
		}
		return out
	})
}

func (m measures) Metrics() []monitoring.Metric {
	profiled := monitoring.Label{Name: "profile", Opaque: true}
	return []monitoring.Metric{
		{Name: "icebath.security.findings", About: "What the last audit of each profile found unsafe and still stands, by how serious",
			Unit: "{finding}", Kind: monitoring.Gauge, Labels: []monitoring.Label{profiled, {Name: "severity", Values: severities}},
			Read: func(ctx context.Context) []monitoring.Point {
				var out []monitoring.Point
				for _, report := range m.reports(ctx) {
					counts := map[string]int{}
					for _, found := range report.Findings {
						if !found.Dismissed {
							counts[found.Severity.String()]++
						}
					}
					for _, severity := range severities {
						out = append(out, monitoring.Point{Labels: map[string]string{"profile": report.Profile, "severity": severity},
							Value: float64(counts[severity])})
					}
				}
				return out
			}},
		{Name: "icebath.security.audited", About: "Time since the last audit of each profile", Unit: "s", Kind: monitoring.Gauge,
			Labels: []monitoring.Label{profiled}, Read: func(ctx context.Context) []monitoring.Point {
				var out []monitoring.Point
				for _, report := range m.reports(ctx) {
					out = append(out, monitoring.Point{Labels: map[string]string{"profile": report.Profile}, Value: time.Since(report.At).Seconds()})
				}
				return out
			}},
	}
}
