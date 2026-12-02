package status

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/monitoring"
	monitoringconfig "github.com/nickheyer/icebath/v2/internal/monitoring/config"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	monitoring *monitoring.Monitoring
}

func Register(host *status.Status, mo *monitoring.Monitoring) {
	host.Register(report{monitoring: mo})
}

// Monitoring in the section of the server: whether the export is on, where it goes and how its last sends went, each signal under it in
// the full report; and whether the measures are served for Prometheus
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	mo := r.monitoring
	plan := mo.Plan()
	export := status.Row{Label: "Monitoring", Value: "Off", Mark: status.Off}
	if plan.On {
		target := plan.Targets[monitoring.SignalMetrics]
		export = status.Row{Label: "Monitoring", Value: "Sends to " + target.Shown, Mark: status.Good}
		var failing, last time.Time
		for _, sent := range mo.Sends() {
			if sent.Failure != "" {
				failing = sent.Tried
				export.Notes = append(export.Notes, strs.Capital(sent.Signal)+": "+sent.Failure)
			}
			if sent.Last.After(last) {
				last = sent.Last
			}
		}
		switch {
		case !failing.IsZero():
			export.Mark = status.Bad
		case !last.IsZero():
			export.Value += ", the last send taken " + strs.Rounded(time.Since(last)) + " ago"
		default:
			export.Value += ", nothing sent yet"
		}
		export.Notes = append(export.Notes, plan.Problems...)
		if ask.Depth != status.Brief {
			for _, signal := range monitoring.Signals {
				target := plan.Targets[signal]
				export.Rows = append(export.Rows, status.Row{Label: strs.Capital(signal), Value: target.Shown + " over " + target.Protocol})
			}
			queued, dropped := mo.Queued()
			row := status.Row{Label: "Events waiting", Value: strs.Number(float64(queued)) + ", " + strs.Number(float64(dropped)) + " dropped"}
			if dropped > 0 {
				row.Mark = status.Warn
			}
			export.Rows = append(export.Rows, row)
		}
	}
	rows := []status.Row{export}
	if ask.Depth != status.Brief {
		cfg := mo.Config()
		scrape := status.Row{Label: "Measures for Prometheus", Value: "Not served", Mark: status.Off}
		if cfg.GetBool(monitoringconfig.Scrape) {
			scrape = status.Row{Label: "Measures for Prometheus", Value: "Served at " + monitoring.ScrapePath + ", " +
				status.Chosen(cfg, monitoringconfig.Access), Mark: status.Good}
		}
		rows = append(rows, scrape)
	}
	return []status.Section{{Name: status.Server, Rows: rows}}
}
