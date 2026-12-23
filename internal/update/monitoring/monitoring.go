package monitoring

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/update"
)

// Interval between checks for update status changes.
const look = 30 * time.Second

// Update event names.
const (
	applied = "icebath.update.applied"
	failed  = "icebath.update.failed"
)

// Possible values for the outcome event label.
var outcomes = []string{update.Going, update.Success, update.Partial, update.FailedOutcome, update.Refused, update.Interrupted, update.Held,
	update.Current}

type measures struct {
	updater *update.Updater
}

// Register adds update metrics and events to the monitoring host.
func Register(host *monitoring.Monitoring, up *update.Updater) {
	host.Register(measures{updater: up})
}

// standing reads the current update status once per collection cycle.
func (m measures) standing(ctx context.Context) update.Standing {
	return monitoring.Shared(ctx, "update.standing", m.updater.Standing)
}

// flag converts a boolean to 1 or 0.
func flag(on bool) float64 {
	if on {
		return 1
	}
	return 0
}

// one builds a metric reader that extracts a single value from the update status.
func (m measures) one(read func(update.Standing) (float64, bool)) func(ctx context.Context) []monitoring.Point {
	return func(ctx context.Context) []monitoring.Point {
		if value, ok := read(m.standing(ctx)); ok {
			return []monitoring.Point{{Value: value}}
		}
		return nil
	}
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.update.available", About: "Whether a newer version is available on the configured channel", Unit: "1",
			Kind: monitoring.Gauge, Read: m.one(func(s update.Standing) (float64, bool) { return flag(s.Offered && s.Offer.Newer()), true })},
		{Name: "icebath.update.checked", About: "Time since the last update check", Unit: "s", Kind: monitoring.Gauge,
			Read: m.one(func(s update.Standing) (float64, bool) {
				return time.Since(s.Offer.Checked).Seconds(), s.Offered && !s.Offer.Checked.IsZero()
			})},
		{Name: "icebath.update.check_failing", About: "Whether the last update check failed", Unit: "1", Kind: monitoring.Gauge,
			Read: m.one(func(s update.Standing) (float64, bool) { return flag(s.Offered && s.Offer.Failure != ""), true })},
		{Name: "icebath.update.going", About: "Whether an update is in progress", Unit: "1", Kind: monitoring.Gauge,
			Read: m.one(func(s update.Standing) (float64, bool) { return flag(s.Going != ""), true })},
		{Name: "icebath.update.owed", About: "Pending post-update steps from the last update", Unit: "{step}", Kind: monitoring.Gauge,
			Read: m.one(func(s update.Standing) (float64, bool) { return float64(len(s.Owed)), true })},
		{Name: "icebath.update.restarts", About: "Pending restarts for processes still running the old version", Unit: "{restart}",
			Kind: monitoring.Gauge, Read: m.one(func(s update.Standing) (float64, bool) {
				restarts := 0
				if s.Last != nil {
					for _, action := range s.Last.Actions {
						if action.Step == update.StepRestart {
							restarts++
						}
					}
				}
				return float64(restarts), true
			})},
		{Name: "icebath.update.interrupted", About: "Whether an update was interrupted", Unit: "1", Kind: monitoring.Gauge,
			Read: m.one(func(s update.Standing) (float64, bool) { return flag(s.Interrupted != ""), true })},
		{Name: "icebath.update.last", About: "Time since the last update started, by outcome", Unit: "s", Kind: monitoring.Gauge,
			Labels: []monitoring.Label{{Name: "outcome", Values: outcomes}}, Read: func(ctx context.Context) []monitoring.Point {
				last := m.standing(ctx).Last
				if last == nil {
					return nil
				}
				return []monitoring.Point{{Labels: map[string]string{"outcome": last.Outcome}, Value: time.Since(last.Started).Seconds()}}
			}},
	}
}

func (measures) Happenings() []monitoring.Happening {
	labels := []monitoring.Label{{Name: "outcome", Values: outcomes}, {Name: "channel"}}
	return []monitoring.Happening{
		{Name: applied, About: "An update installed a new version of icebath", Severity: monitoring.Info, Labels: labels,
			Values: []string{"duration"}},
		{Name: failed, About: "An icebath update failed or was interrupted", Severity: monitoring.Error, Labels: labels,
			Values: []string{"duration"}},
	}
}

// Watch polls the latest update receipt every 30s and emits events when an update finishes or fails. It reads only the receipts, which
// is all an event needs, rather than the whole update status.
func (m measures) Watch(ctx context.Context, tell func(monitoring.Event)) {
	seen := ""
	first := true
	for {
		if history := m.updater.History(); len(history) > 0 && history[0].Outcome != update.Going {
			last := history[0]
			key := last.ID + "\x00" + last.Outcome
			if !first && key != seen {
				event := monitoring.Event{Name: applied, Labels: map[string]string{"outcome": last.Outcome, "channel": last.Channel},
					At: last.Finished}
				if !last.Finished.IsZero() {
					event.Values = map[string]float64{"duration": last.Finished.Sub(last.Started).Seconds()}
				}
				switch last.Outcome {
				case update.FailedOutcome, update.Interrupted:
					event.Name, event.Cause = failed, monitoring.Classify(last.Reason)
					tell(event)
				case update.Success, update.Partial:
					tell(event)
				}
			}
			seen = key
		}
		first = false
		timer := time.NewTimer(look)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
