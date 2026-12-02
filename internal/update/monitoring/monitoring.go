package monitoring

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/update"
)

// How often the updates are looked at for what changed
const look = 30 * time.Second

// Kinds of event of the updates
const (
	applied = "icebath.update.applied"
	failed  = "icebath.update.failed"
)

// How an update ends, as the label names it
var outcomes = []string{update.Going, update.Success, update.Partial, update.FailedOutcome, update.Refused, update.Interrupted, update.Held,
	update.Current}

type measures struct {
	updater *update.Updater
}

// What the updates measure of icebath and tell of: a newer version waiting, how long ago the last look was and whether it failed, an
// update going on, what the last one owes, and each update as it ends
func Register(host *monitoring.Monitoring, up *update.Updater) {
	host.Register(measures{updater: up})
}

// How the updates stand, read once for every measure of a collection
func (m measures) standing(ctx context.Context) update.Standing {
	return monitoring.Shared(ctx, "update.standing", m.updater.Standing)
}

// One for true, zero for false
func flag(on bool) float64 {
	if on {
		return 1
	}
	return 0
}

// A measure of one value read from how the updates stand, none when read says there is none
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
		{Name: "icebath.update.available", About: "Whether the channel this install follows has a newer version", Unit: "1",
			Kind: monitoring.Gauge, Read: m.one(func(s update.Standing) (float64, bool) { return flag(s.Offered && s.Offer.Newer()), true })},
		{Name: "icebath.update.checked", About: "Time since the last look for a newer version", Unit: "s", Kind: monitoring.Gauge,
			Read: m.one(func(s update.Standing) (float64, bool) {
				return time.Since(s.Offer.Checked).Seconds(), s.Offered && !s.Offer.Checked.IsZero()
			})},
		{Name: "icebath.update.check_failing", About: "Whether the last look for a newer version failed", Unit: "1", Kind: monitoring.Gauge,
			Read: m.one(func(s update.Standing) (float64, bool) { return flag(s.Offered && s.Offer.Failure != ""), true })},
		{Name: "icebath.update.going", About: "Whether an update of this install is going on", Unit: "1", Kind: monitoring.Gauge,
			Read: m.one(func(s update.Standing) (float64, bool) { return flag(s.Going != ""), true })},
		{Name: "icebath.update.owed", About: "Steps the last update still owes", Unit: "{step}", Kind: monitoring.Gauge,
			Read: m.one(func(s update.Standing) (float64, bool) { return float64(len(s.Owed)), true })},
		{Name: "icebath.update.restarts", About: "Restarts the last update asks of processes still running the old version", Unit: "{restart}",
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
		{Name: "icebath.update.interrupted", About: "Whether an update was cut short part way", Unit: "1", Kind: monitoring.Gauge,
			Read: m.one(func(s update.Standing) (float64, bool) { return flag(s.Interrupted != ""), true })},
		{Name: "icebath.update.last", About: "Time since the last update began, by how it ended", Unit: "s", Kind: monitoring.Gauge,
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
		{Name: applied, About: "An update put a new version of icebath in place", Severity: monitoring.Info, Labels: labels,
			Values: []string{"duration"}},
		{Name: failed, About: "An update of icebath failed or was cut short", Severity: monitoring.Error, Labels: labels,
			Values: []string{"duration"}},
	}
}

// Looks at the last update every thirty seconds and tells of each that ended since the last look: put in place, or failed
func (m measures) Watch(ctx context.Context, tell func(monitoring.Event)) {
	seen := ""
	first := true
	for {
		if last := m.updater.Standing().Last; last != nil && last.Outcome != update.Going {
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
