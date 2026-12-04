package monitoring

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/runtimes"
)

type measures struct {
	runtimes *runtimes.Runtimes
}

// What the runtimes measure of themselves: those running and their plugins, the calls they managed and how often they ended. And the
// events of a runtime that ended, a plugin that refused a call and a call that went on without Relay, told as they happen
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
		{Name: runtimes.HappeningExited, About: "The NeMo Relay runtime of a profile ended on its own", Severity: monitoring.Warning,
			Labels: []monitoring.Label{profile}},
		{Name: runtimes.HappeningRefused, About: "A NeMo Relay plugin refused a tool call or a model request", Severity: monitoring.Info,
			Labels: []monitoring.Label{profile, kind}},
		{Name: runtimes.HappeningFallback, About: "A tool call or a model request went on without NeMo Relay", Severity: monitoring.Warning,
			Labels: []monitoring.Label{profile, kind}},
	}
}

// A measure of each profile with a runtime, read from what its host counts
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
		{Name: "icebath.nemorelay.running", About: "Whether the NeMo Relay runtime of each profile runs", Unit: "1", Kind: monitoring.Gauge,
			Labels: profile, Read: m.each(func(s runtimes.Standing) float64 {
				if s.Phase == runtimes.Running {
					return 1
				}
				return 0
			})},
		{Name: "icebath.nemorelay.plugins", About: "NeMo Relay plugins on for each profile", Unit: "{plugin}", Kind: monitoring.Gauge, Labels: profile,
			Read: m.each(func(s runtimes.Standing) float64 {
				on := 0
				for _, plugin := range s.Plugins.Plugins {
					if plugin.State == bridge.HeldLoaded {
						on++
					}
				}
				return float64(on)
			})},
		{Name: "icebath.nemorelay.sessions", About: "Sessions with a scope in the NeMo Relay runtime of each profile", Unit: "{session}",
			Kind: monitoring.Gauge, Labels: profile, Read: m.each(func(s runtimes.Standing) float64 { return float64(s.Sessions) })},
		{Name: "icebath.nemorelay.calls", About: "Tool calls, model requests and streamed replies that went through NeMo Relay", Unit: "{call}",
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
		{Name: "icebath.nemorelay.lost", About: "Steps of NeMo Relay that took too long, their spans lost", Unit: "{step}", Kind: monitoring.Counter,
			Labels: profile, Read: m.each(func(s runtimes.Standing) float64 { return float64(s.Counts.Lost) })},
		{Name: "icebath.nemorelay.exits", About: "Times the NeMo Relay runtime of each profile ended on its own", Unit: "{exit}", Kind: monitoring.Counter,
			From: runtimes.HappeningExited, Labels: profile},
		{Name: "icebath.nemorelay.refusals", About: "Calls a NeMo Relay plugin refused", Unit: "{call}", Kind: monitoring.Counter,
			From: runtimes.HappeningRefused, Labels: kind},
		{Name: "icebath.nemorelay.fallbacks", About: "Calls that went on without NeMo Relay", Unit: "{call}", Kind: monitoring.Counter,
			From: runtimes.HappeningFallback, Labels: kind},
	}
}
