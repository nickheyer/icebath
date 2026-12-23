package status

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	monitoringconfig "github.com/lotekrelay/icebath/v2/internal/monitoring/config"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	monitoring *monitoring.Monitoring
}

func Register(host *status.Status, mo *monitoring.Monitoring) {
	host.Register(report{monitoring: mo})
}

// Sections builds the monitoring and Prometheus status rows for the server section.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	mo := r.monitoring
	plan := mo.Plan()
	export := status.Row{Label: "Monitoring", Value: "Off", Mark: status.Off}
	if plan.On {
		target := plan.Targets[monitoring.SignalMetrics]
		export = status.Row{Label: "Monitoring", Value: "Exporting to " + target.Shown, Mark: status.Good}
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
			export.Value += " (last accepted " + strs.Rounded(time.Since(last)) + " ago)"
		default:
			export.Value += " (no sends yet)"
		}
		export.Notes = append(export.Notes, plan.Problems...)
		if ask.Depth != status.Brief {
			for _, signal := range monitoring.Signals {
				target := plan.Targets[signal]
				export.Rows = append(export.Rows, status.Row{Label: strs.Capital(signal), Value: target.Shown + " over " + target.Protocol})
			}
			queued, dropped := mo.Queued()
			row := status.Row{Label: "Queued events", Value: strs.Number(float64(queued)) + ", " + strs.Number(float64(dropped)) + " dropped"}
			if dropped > 0 {
				row.Mark = status.Warn
			}
			export.Rows = append(export.Rows, row)
		}
	}
	rows := []status.Row{export}
	if ask.Depth != status.Brief {
		cfg := mo.Config()
		scrape := status.Row{Label: "Prometheus metrics", Value: "Disabled", Mark: status.Off}
		if cfg.GetBool(monitoringconfig.Scrape) {
			scrape = status.Row{Label: "Prometheus metrics", Value: "Served at " + monitoring.ScrapePath + ", " +
				status.Chosen(cfg, monitoringconfig.Access), Mark: status.Good}
		}
		rows = append(rows, scrape)
	}
	return []status.Section{{Name: status.Server, Rows: rows}}
}
