package monitoring

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/power"
	powerconfig "github.com/lotekrelay/icebath/v2/internal/power/config"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Power event names.
const (
	source = "icebath.power.source"
	low    = "icebath.power.low"
)

// look is the battery polling interval.
const look = 30 * time.Second

var (
	kinds   = []string{powerconfig.Downloads, powerconfig.Indexing, powerconfig.Upkeep}
	sources = []string{"battery", "wall"}
	lows    = []string{proc.BatteryBad, proc.BatteryCritical}
)

type measures struct {
	config *config.Config
}

// Register adds power metrics and events for paused tasks, power source changes, and low battery alerts.
func Register(host *monitoring.Monitoring, cfg *config.Config) {
	host.Register(measures{config: cfg})
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.power.waiting", About: "Background tasks waiting for AC power, by kind", Unit: "{work}",
			Kind: monitoring.Gauge, Labels: []monitoring.Label{{Name: "kind", Values: kinds}},
			Read: func(context.Context) []monitoring.Point {
				counts := map[string]int{}
				for _, w := range power.Waiting(m.config) {
					counts[w.Kind]++
				}
				var out []monitoring.Point
				for _, kind := range kinds {
					out = append(out, monitoring.Point{Labels: map[string]string{"kind": kind}, Value: float64(counts[kind])})
				}
				return out
			}},
	}
}

func (measures) Happenings() []monitoring.Happening {
	return []monitoring.Happening{
		{Name: source, About: "System switched between battery and AC power", Severity: monitoring.Info,
			Labels: []monitoring.Label{{Name: "source", Values: sources}}, Values: []string{"charge"}},
		{Name: low, About: "Battery level dropped to bad or critical while discharging", Severity: monitoring.Warning,
			Labels: []monitoring.Label{{Name: "category", Values: lows}}, Values: []string{"charge"}},
	}
}

// Watch polls the battery at each look interval and emits events on power source transitions or low-battery states.
func (measures) Watch(ctx context.Context, tell func(monitoring.Event)) {
	was, prevLow, first := "", "", true
	for {
		if b, has := proc.ReadBattery(); has {
			now := ""
			switch {
			case b.Draining:
				now = "battery"
			case b.Plugged:
				now = "wall"
			}
			charge := map[string]float64{}
			if b.Percent >= 0 {
				charge["charge"] = float64(b.Percent) / 100
			}
			if now != "" && now != was && !first {
				tell(monitoring.Event{Name: source, Labels: map[string]string{"source": now}, Values: charge})
			}
			if now != "" {
				was = now
			}
			category := b.Category()
			if !b.Draining || category != proc.BatteryBad && category != proc.BatteryCritical {
				prevLow = ""
			} else if category != prevLow {
				prevLow = category
				tell(monitoring.Event{Name: low, Labels: map[string]string{"category": category}, Values: charge})
			}
			first = false
		}
		timer := time.NewTimer(look)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
