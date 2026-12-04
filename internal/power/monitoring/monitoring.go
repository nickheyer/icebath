package monitoring

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/power"
	powerconfig "github.com/nickheyer/icebath/v2/internal/power/config"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Kinds of event of the power of this computer
const (
	source = "icebath.power.source"
	low    = "icebath.power.low"
)

// How often the battery is looked at for what changed
const look = 30 * time.Second

var (
	kinds   = []string{powerconfig.Downloads, powerconfig.Indexing, powerconfig.Upkeep}
	sources = []string{"battery", "wall"}
	lows    = []string{proc.BatteryBad, proc.BatteryCritical}
)

type measures struct {
	config *config.Config
}

// What the power of this computer measures and tells of: the background work waiting for the wall by its kind, the computer going onto
// its battery or back onto the wall, and its battery falling to bad or critical
func Register(host *monitoring.Monitoring, cfg *config.Config) {
	host.Register(measures{config: cfg})
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.power.waiting", About: "Background work waiting for the computer to be plugged in, by kind", Unit: "{work}",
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
		{Name: source, About: "The computer went onto its battery or back onto the wall", Severity: monitoring.Info,
			Labels: []monitoring.Label{{Name: "source", Values: sources}}, Values: []string{"charge"}},
		{Name: low, About: "The computer's battery dropped to bad or critical while discharging", Severity: monitoring.Warning,
			Labels: []monitoring.Label{{Name: "category", Values: lows}}, Values: []string{"charge"}},
	}
}

// Looks at the battery every half a minute while icebath runs, telling the computer going onto its battery or the wall, and its charge
// falling into bad or critical while it drains, each once until it changes again. Nothing on a computer without one
func (measures) Watch(ctx context.Context, tell func(monitoring.Event)) {
	was, fell, first := "", "", true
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
				fell = ""
			} else if category != fell {
				fell = category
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
