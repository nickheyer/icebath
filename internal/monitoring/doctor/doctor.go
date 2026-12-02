package doctor

import (
	"context"
	"strconv"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	monitoringconfig "github.com/nickheyer/icebath/v2/internal/monitoring/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	monitoring *monitoring.Monitoring
}

// What the doctor checks of monitoring: the export set up whole and going, whether the collector answers, and /metrics with a token
func Register(host *doctor.Doctor, mo *monitoring.Monitoring) {
	host.Register(checks{monitoring: mo})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "monitoring.export", Title: "Export to a collector", Area: doctor.AreaNetwork, Order: 60, Run: c.export},
		{Name: "monitoring.collector", Title: "The collector", Area: doctor.AreaNetwork, Order: 61, Reach: doctor.Online, Run: c.collector},
		{Name: "monitoring.scrape", Title: "Measures for Prometheus", Area: doctor.AreaNetwork, Order: 62, Run: c.scrape},
	}
}

// Whether the export, when it is on, is set up whole and goes: a header whose variable is not set, certificates that do not read, the key
// of the ids not kept, a signal whose sends fail, events dropped as too many waited, what the collector refused
func (c checks) export(context.Context, *config.Config) ([]doctor.Finding, error) {
	mo := c.monitoring
	plan := mo.Plan()
	if !plan.On {
		return nil, nil
	}
	var findings []doctor.Finding
	for i, problem := range plan.Problems {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "The export is not set up whole", Detail: problem,
			Fix: "Set the variable each header names, or give the certificate files, in /settings monitoring.", Key: "setup." + strconv.Itoa(i)})
	}
	if issue := mo.KeyIssue(); issue != "" {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "The ids sent to the collector change at every start", Detail: issue,
			Fix: "Make the monitoring folder of the settings folder writable by the user icebath runs as.", Key: "key"})
	}
	for _, sent := range mo.Sends() {
		switch {
		case sent.Failure != "":
			findings = append(findings, doctor.Finding{Status: doctor.Fail, Text: "The collector does not take the " + sent.Signal,
				Detail: sent.Failure, Fix: "Check the address and the headers in /settings monitoring, and that the collector runs. /monitoring " +
					"test sends again.", Key: "failing." + sent.Signal})
		case sent.Refused > 0:
			findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "The collector refused some of the " + sent.Signal,
				Detail: strs.Number(float64(sent.Refused)) + " refused since this process started",
				Fix:    "Read the log of the collector for why it refuses them.", Key: "refused." + sent.Signal})
		}
	}
	if _, dropped := mo.Queued(); dropped > 0 {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "Events were dropped unsent as too many waited",
			Detail: strs.Number(float64(dropped)) + " since this process started",
			Fix:    "Raise Events waiting in /settings monitoring, or see why the collector takes them slowly.", Key: "dropped"})
	}
	if len(findings) > 0 {
		return findings, nil
	}
	target := plan.Targets[monitoring.SignalMetrics]
	text := "The export sends to " + target.Shown
	for _, sent := range mo.Sends() {
		if !sent.Last.IsZero() {
			text += ", the last send taken " + strs.Rounded(time.Since(sent.Last)) + " ago"
			break
		}
	}
	return []doctor.Finding{{Status: doctor.Good, Text: text}}, nil
}

// Whether the collector takes a request of each signal the export sends, asked with requests that carry nothing
func (c checks) collector(ctx context.Context, _ *config.Config) ([]doctor.Finding, error) {
	if !c.monitoring.Plan().On {
		return nil, nil
	}
	var findings []doctor.Finding
	for _, tried := range c.monitoring.Reach(ctx) {
		switch {
		case tried.Skipped:
		case tried.Went:
			findings = append(findings, doctor.Finding{Status: doctor.Good, Text: "The collector takes the " + tried.Signal, Detail: tried.Where,
				Key: tried.Signal})
		default:
			findings = append(findings, doctor.Finding{Status: doctor.Fail, Text: "The collector does not take the " + tried.Signal,
				Detail: tried.Said, Fix: "Check that the collector runs at " + tried.Where + " and takes " + tried.Protocol + ", and the headers " +
					"in /settings monitoring.", Key: tried.Signal})
		}
	}
	return findings, nil
}

// Whether /metrics, when it is served and asks a token, has one a scrape job can carry
func (c checks) scrape(context.Context, *config.Config) ([]doctor.Finding, error) {
	root := c.monitoring.Config()
	if !root.GetBool(monitoringconfig.Scrape) || root.GetString(monitoringconfig.Access) == monitoringconfig.Open {
		return nil, nil
	}
	token := root.Getenv(monitoringconfig.TokenVariable)
	switch {
	case token == "":
		return []doctor.Finding{{Status: doctor.Warn, Text: "The measures are served for Prometheus and no token is set yet",
			Fix: "Copy the token in /monitoring, which makes it, and give it to the scrape job as a bearer token.", Key: "token",
			Repair: func(context.Context) (string, error) {
				if _, err := c.monitoring.Token(); err != nil {
					return "", err
				}
				return "Made the token, kept as " + monitoringconfig.TokenVariable + ". Copy it in /monitoring.", nil
			}}}, nil
	case len(token) < 16:
		return []doctor.Finding{{Status: doctor.Fail, Text: "The token of /metrics is too short to let anyone in",
			Fix: "Set " + monitoringconfig.TokenVariable + " to 16 characters or more in the .env of the profile the server runs on.",
			Key: "short"}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "The measures are served for Prometheus to whoever gives the token"}}, nil
}
