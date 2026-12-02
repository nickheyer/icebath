package monitoring

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/loops/server"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

type measures struct {
	config *config.Config
	loops  *server.Loops
}

// What the loops measure of themselves: the loops and the heartbeats of each profile's sessions
func Register(registry *monitoring.Registry, cfg *config.Config, loops *server.Loops) {
	registry.Register(measures{config: cfg, loops: loops})
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.loops", About: "Loops and heartbeats of the sessions of each profile", Unit: "{loop}", Kind: monitoring.Gauge,
			Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "kind", Values: []string{"loop", "heartbeat"}}},
			Read: func(ctx context.Context) []monitoring.Point {
				names, err := profile.Names(m.config)
				if err != nil {
					return nil
				}
				var out []monitoring.Point
				for _, name := range names {
					entries, err := m.loops.List(ctx, m.config.In(name))
					if err != nil {
						continue
					}
					loops, beats := 0, 0
					for _, entry := range entries {
						if entry.Loop != nil {
							loops++
						} else {
							beats++
						}
					}
					out = append(out, monitoring.Point{Labels: map[string]string{"profile": name, "kind": "loop"}, Value: float64(loops)},
						monitoring.Point{Labels: map[string]string{"profile": name, "kind": "heartbeat"}, Value: float64(beats)})
				}
				return out
			}},
	}
}
