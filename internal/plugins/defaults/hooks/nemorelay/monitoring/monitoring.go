package monitoring

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/runtimes"
)

type measures struct {
	runtimes *runtimes.Runtimes
}

// Register registers NeMo Relay metrics and forwards runtime events to the monitoring host.
func Register(registry *monitoring.Registry, rt *runtimes.Runtimes) {
	registry.Register(measures{runtimes: rt})
	rt.Telling(func(event monitoring.Event) {
		if host := registry.Host(); host != nil {
			host.Tell(event)
		}
	})
}

func (m measures) Happenings() []monitoring.Happening {
	profile := monitoring.Label{Name: "profile", Opaque: true}
	kind := monitoring.Label{Name: "kind", Values: []string{"tool", "model", "stream"}}
	return []monitoring.Happening{
		{Name: runtimes.HappeningExited, About: "A profile's NeMo Relay runtime exited unexpectedly", Severity: monitoring.Warning,
			Labels: []monitoring.Label{profile}},
		{Name: runtimes.HappeningRefused, About: "A NeMo Relay plugin rejected a tool call or model request", Severity: monitoring.Info,
			Labels: []monitoring.Label{profile, kind}},
		{Name: runtimes.HappeningFallback, About: "A tool call or model request bypassed NeMo Relay", Severity: monitoring.Warning,
			Labels: []monitoring.Label{profile, kind}},
	}
}

// each builds a metric reader across active runtime hosts.
func (m measures) each(read func(standing runtimes.Standing) float64) func(context.Context) []monitoring.Point {
	return func(ctx context.Context) []monitoring.Point {
		var out []monitoring.Point
		for _, h := range m.runtimes.Hosts() {
			out = append(out, monitoring.Point{Labels: map[string]string{"profile": h.Profile}, Value: read(h.Standing())})
		}
		return out
	}
}

func (m measures) Metrics() []monitoring.Metric {
	profile := []monitoring.Label{{Name: "profile", Opaque: true}}
	kind := []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "kind", Values: []string{"tool", "model", "stream"}}}
	return []monitoring.Metric{
		{Name: "icebath.nemorelay.running", About: "Whether each profile's NeMo Relay runtime is running", Unit: "1", Kind: monitoring.Gauge,
			Labels: profile, Read: m.each(func(s runtimes.Standing) float64 {
				if s.Phase == runtimes.Running {
					return 1
				}
				return 0
			})},
		{Name: "icebath.nemorelay.plugins", About: "Loaded NeMo Relay plugins per profile", Unit: "{plugin}", Kind: monitoring.Gauge, Labels: profile,
			Read: m.each(func(s runtimes.Standing) float64 {
				on := 0
				for _, plugin := range s.Plugins.Plugins {
					if plugin.State == bridge.HeldLoaded {
						on++
					}
				}
				return float64(on)
			})},
		{Name: "icebath.nemorelay.sessions", About: "Active sessions in each profile's NeMo Relay runtime", Unit: "{session}",
			Kind: monitoring.Gauge, Labels: profile, Read: m.each(func(s runtimes.Standing) float64 { return float64(s.Sessions) })},
		{Name: "icebath.nemorelay.calls", About: "Tool calls, model requests, and streamed responses processed by NeMo Relay", Unit: "{call}",
			Kind: monitoring.Counter, Labels: kind, Read: func(context.Context) []monitoring.Point {
				var out []monitoring.Point
				for _, h := range m.runtimes.Hosts() {
					counts := h.Standing().Counts
					for name, value := range map[string]int{"tool": counts.Tools, "model": counts.Models, "stream": counts.Streams} {
						out = append(out, monitoring.Point{Labels: map[string]string{"profile": h.Profile, "kind": name}, Value: float64(value)})
					}
				}
				return out
			}},
		{Name: "icebath.nemorelay.lost", About: "NeMo Relay recording steps dropped due to timeout", Unit: "{step}", Kind: monitoring.Counter,
			Labels: profile, Read: m.each(func(s runtimes.Standing) float64 { return float64(s.Counts.Lost) })},
		{Name: "icebath.nemorelay.exits", About: "Unexpected exits of each profile's NeMo Relay runtime", Unit: "{exit}", Kind: monitoring.Counter,
			From: runtimes.HappeningExited, Labels: profile},
		{Name: "icebath.nemorelay.refusals", About: "Calls rejected by a NeMo Relay plugin", Unit: "{call}", Kind: monitoring.Counter,
			From: runtimes.HappeningRefused, Labels: kind},
		{Name: "icebath.nemorelay.fallbacks", About: "Calls that bypassed NeMo Relay", Unit: "{call}", Kind: monitoring.Counter,
			From: runtimes.HappeningFallback, Labels: kind},
	}
}
