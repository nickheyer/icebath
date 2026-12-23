package doctor

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	monitoringconfig "github.com/lotekrelay/icebath/v2/internal/monitoring/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	monitoring *monitoring.Monitoring
}

// Register adds monitoring health checks to the doctor.
func Register(host *doctor.Doctor, mo *monitoring.Monitoring) {
	host.Register(checks{monitoring: mo})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "monitoring.export", Title: "Collector export", Area: doctor.AreaNetwork, Order: 60, Run: c.export},
		{Name: "monitoring.collector", Title: "Collector connectivity", Area: doctor.AreaNetwork, Order: 61, Reach: doctor.Online, Run: c.collector},
		{Name: "monitoring.scrape", Title: "Prometheus metrics", Area: doctor.AreaNetwork, Order: 62, Run: c.scrape},
	}
}

// export checks telemetry export configuration and delivery health.
func (c checks) export(context.Context, *config.Config) ([]doctor.Finding, error) {
	mo := c.monitoring
	plan := mo.Plan()
	if !plan.On {
		return nil, nil
	}
	var findings []doctor.Finding
	for i, problem := range plan.Problems {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "Telemetry export configuration is incomplete", Detail: problem,
			Fix: "Set the missing header environment variables or certificate paths in /settings monitoring.", Key: "setup." + strconv.Itoa(i)})
	}
	if issue := mo.KeyIssue(); issue != "" {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "Exported IDs regenerate on every restart", Detail: issue,
			Fix: "Make the monitoring directory inside the config directory writable by the icebath user.", Key: "key"})
	}
	for _, sent := range mo.Sends() {
		switch {
		case sent.Failure != "":
			findings = append(findings, doctor.Finding{Status: doctor.Fail, Text: "Collector rejected " + sent.Signal,
				Detail: sent.Failure, Fix: "Verify the collector URL and headers in /settings monitoring, and ensure the collector is running. Run /monitoring test to retry.",
				Key: "failing." + sent.Signal})
		case sent.Refused > 0:
			findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "Collector rejected some " + sent.Signal + " items",
				Detail: strs.Number(float64(sent.Refused)) + " rejected since process start",
				Fix:    "Check the collector logs for details.", Key: "refused." + sent.Signal})
		}
	}
	if _, dropped := mo.Queued(); dropped > 0 {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "Events were dropped because the export queue filled up",
			Detail: strs.Number(float64(dropped)) + " dropped since process start",
			Fix:    "Increase Queue size in /settings monitoring, or check why the collector is slow to accept exports.", Key: "dropped"})
	}
	if len(findings) > 0 {
		return findings, nil
	}
	target := plan.Targets[monitoring.SignalMetrics]
	text := "Exporting telemetry to " + target.Shown
	for _, sent := range mo.Sends() {
		if !sent.Last.IsZero() {
			text += " (last accepted " + strs.Rounded(time.Since(sent.Last)) + " ago)"
			break
		}
	}
	return []doctor.Finding{{Status: doctor.Good, Text: text}}, nil
}

// collector probes connectivity for each enabled telemetry signal.
func (c checks) collector(ctx context.Context, _ *config.Config) ([]doctor.Finding, error) {
	if !c.monitoring.Plan().On {
		return nil, nil
	}
	var findings []doctor.Finding
	for _, tried := range c.monitoring.Reach(ctx) {
		switch {
		case tried.Skipped:
		case tried.Went:
			findings = append(findings, doctor.Finding{Status: doctor.Good, Text: "Collector accepted " + tried.Signal, Detail: tried.Where,
				Key: tried.Signal})
		default:
			findings = append(findings, doctor.Finding{Status: doctor.Fail, Text: "Collector rejected " + tried.Signal,
				Detail: tried.Said, Fix: "Verify that a collector is running at " + tried.Where + " accepting " + tried.Protocol + ", and check headers in /settings monitoring.",
				Key: tried.Signal})
		}
	}
	return findings, nil
}

// scrape verifies that /metrics has a valid bearer token when token access is required.
func (c checks) scrape(context.Context, *config.Config) ([]doctor.Finding, error) {
	root := c.monitoring.Config()
	access := root.GetString(monitoringconfig.Access)
	if !root.GetBool(monitoringconfig.Scrape) || access == monitoringconfig.Open {
		return nil, nil
	}
	token := strings.TrimSpace(root.Getenv(monitoringconfig.TokenVariable))
	switch {
	case token == "" && access == monitoringconfig.Local:
		return []doctor.Finding{{Status: doctor.Good, Text: "Prometheus metrics are served locally without requiring a bearer token"}}, nil
	case token == "":
		return []doctor.Finding{{Status: doctor.Warn, Text: "Prometheus metrics are enabled without a bearer token",
			Fix: "Get the token with /monitoring token, which makes one the first time, and send it as a bearer token in your scrape " +
				"config.", Key: "token",
			Repair: func(context.Context) (string, error) {
				if _, err := c.monitoring.Token(); err != nil {
					return "", err
				}
				return "Made a /metrics token and saved it as " + monitoringconfig.TokenVariable + ". Get it with /monitoring token.", nil
			}}}, nil
	case len(token) < 16:
		return []doctor.Finding{{Status: doctor.Fail, Text: "The /metrics token is too short, so authenticated requests are rejected",
			Fix: "Set " + monitoringconfig.TokenVariable + " to 16 characters or more in the server profile's .env.",
			Key: "short"}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Prometheus metrics are served with bearer token authentication"}}, nil
}
