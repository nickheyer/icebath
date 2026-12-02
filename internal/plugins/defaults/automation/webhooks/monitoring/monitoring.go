package monitoring

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/server"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

type measures struct {
	config *config.Config
	hooks  *server.Service
}

// What the webhooks measure of themselves: the webhooks each profile keeps on, whether the listener listens, and whether an icebath takes
// the events of each profile
func Register(registry *monitoring.Registry, cfg *config.Config, hooks *server.Service) {
	registry.Register(measures{config: cfg, hooks: hooks})
}

// One for true, zero for false
func flag(on bool) float64 {
	if on {
		return 1
	}
	return 0
}

// A measure of each profile, read from its settings
func (m measures) each(read func(cfg *config.Config) (float64, bool)) func(context.Context) []monitoring.Point {
	return func(context.Context) []monitoring.Point {
		names, err := profile.Names(m.config)
		if err != nil {
			return nil
		}
		var out []monitoring.Point
		for _, name := range names {
			if value, ok := read(m.config.In(name)); ok {
				out = append(out, monitoring.Point{Labels: map[string]string{"profile": name}, Value: value})
			}
		}
		return out
	}
}

func (m measures) Metrics() []monitoring.Metric {
	labels := []monitoring.Label{{Name: "profile", Opaque: true}}
	return []monitoring.Metric{
		{Name: "icebath.webhooks", About: "Webhooks each profile keeps turned on", Unit: "{webhook}", Kind: monitoring.Gauge, Labels: labels,
			Read: m.each(func(cfg *config.Config) (float64, bool) {
				hooks, _, err := m.hooks.Hooks(cfg)
				if err != nil {
					return 0, false
				}
				on := 0
				for _, hook := range hooks {
					if !hook.Disabled {
						on++
					}
				}
				return float64(on), true
			})},
		{Name: "icebath.webhooks.listening", About: "Whether something listens for the events of the webhooks", Unit: "1",
			Kind: monitoring.Gauge, Read: func(context.Context) []monitoring.Point {
				return []monitoring.Point{{Value: flag(m.hooks.Listener(m.config).GetListening())}}
			}},
		{Name: "icebath.webhooks.served", About: "Whether an icebath takes the events of the webhooks of each profile", Unit: "1",
			Kind: monitoring.Gauge, Labels: labels, Read: m.each(func(cfg *config.Config) (float64, bool) {
				return flag(m.hooks.Listener(cfg).GetServed()), true
			})},
	}
}
