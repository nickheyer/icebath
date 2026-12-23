package monitoring

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/botdesktop"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

// Valid values for the desktop lease holder label.
var holders = []string{botdesktop.Human, botdesktop.Agent}

type measures struct {
	config  *config.Config
	desktop *botdesktop.Desktop
}

// Register registers agent desktop running and lease metrics.
func Register(host *monitoring.Monitoring, cfg *config.Config, bd *botdesktop.Desktop) {
	host.Register(measures{config: cfg, desktop: bd})
}

// bit converts a boolean to 1 or 0.
func bit(on bool) float64 {
	if on {
		return 1
	}
	return 0
}

func (m measures) Metrics() []monitoring.Metric {
	profiled := monitoring.Label{Name: "profile", Opaque: true}
	return []monitoring.Metric{
		{Name: "icebath.desktop.running", About: "Whether each profile's agent desktop is running", Unit: "1",
			Kind: monitoring.Gauge, Labels: []monitoring.Label{profiled}, Read: func(ctx context.Context) []monitoring.Point {
				names, err := profile.Names(m.config)
				if err != nil {
					return nil
				}
				var out []monitoring.Point
				for _, name := range names {
					cfg := m.config.In(name)
					if m.desktop.Resolve(cfg).Where == botdesktop.Refused {
						continue
					}
					standing, err := m.desktop.Status(ctx, cfg)
					if err != nil || !standing.Supported || !standing.Installed {
						continue
					}
					out = append(out, monitoring.Point{Labels: map[string]string{"profile": name}, Value: bit(standing.Running)})
				}
				return out
			}},
		{Name: "icebath.desktop.held", About: "Number of agent desktops by current controller", Unit: "{desktop}", Kind: monitoring.Gauge,
			Labels: []monitoring.Label{{Name: "by", Values: holders}}, Read: func(context.Context) []monitoring.Point {
				names, err := profile.Names(m.config)
				if err != nil {
					return nil
				}
				counts := map[string]int{}
				for _, name := range names {
					if holder := m.desktop.Lease(m.config.In(name)).Holder; holder != "" {
						counts[holder]++
					}
				}
				var out []monitoring.Point
				for _, holder := range holders {
					out = append(out, monitoring.Point{Labels: map[string]string{"by": holder}, Value: float64(counts[holder])})
				}
				return out
			}},
	}
}
