package monitoring

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/memory"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

// targets lists built-in memory file labels for metric dimensions.
var targets = []string{memory.Notes, memory.User}

type measures struct {
	config *config.Config
	memory *memory.Memory
}

// called is the monitoring event emitted for each external memory service lifecycle call.
const called = "icebath.memory.call"

// outcomes lists valid outcome label values for memory service call metrics.
var outcomes = []string{"ok", "failed", "late", "skipped"}

// Register registers memory gauges (usage, limits, pending approvals) and subscribes to external service call telemetry.
func Register(host *monitoring.Monitoring, cfg *config.Config, mh *memory.Memory) {
	host.Register(measures{config: cfg, memory: mh})
	mh.Telling(func(told memory.Told) {
		host.Tell(monitoring.Event{Name: called, Labels: map[string]string{"call": told.Call, "outcome": told.Outcome},
			Values: map[string]float64{"duration": told.Took.Seconds()}})
	})
}

func (measures) Happenings() []monitoring.Happening {
	return []monitoring.Happening{{Name: called, About: "An external memory service call at a session event", Severity: monitoring.Info,
		Labels: []monitoring.Label{{Name: "call", Values: memory.Calls}, {Name: "outcome", Values: outcomes}}, Values: []string{"duration"}}}
}

// each evaluates a metric reader across every profile's memory store.
func (m measures) each(read func(store *memory.Store, profile string) []monitoring.Point) func(context.Context) []monitoring.Point {
	return func(context.Context) []monitoring.Point {
		names, err := profile.Names(m.config)
		if err != nil {
			return nil
		}
		var out []monitoring.Point
		for _, name := range names {
			out = append(out, read(m.memory.StoreOf(m.memory.Own(m.config.In(name))), name)...)
		}
		return out
	}
}

// characters returns a reader for either current character usage (most=false) or configured character limits (most=true).
func (m measures) characters(most bool) func(context.Context) []monitoring.Point {
	return m.each(func(store *memory.Store, name string) []monitoring.Point {
		var out []monitoring.Point
		for _, target := range targets {
			if !store.Enabled(target) {
				continue
			}
			_, used := store.Held(target)
			if most {
				used = store.Limit(target)
			}
			out = append(out, monitoring.Point{Labels: map[string]string{"profile": name, "file": target}, Value: float64(used)})
		}
		return out
	})
}

func (m measures) Metrics() []monitoring.Metric {
	profiled := monitoring.Label{Name: "profile", Opaque: true}
	files := []monitoring.Label{profiled, {Name: "file", Values: targets}}
	moments := []monitoring.Label{{Name: "call", Values: memory.Calls}, {Name: "outcome", Values: outcomes}}
	return []monitoring.Metric{
		{Name: "icebath.memory.calls", About: "External memory service calls by event and outcome", Unit: "{call}",
			Kind: monitoring.Counter, Labels: moments, From: called},
		{Name: "icebath.memory.call.duration", About: "Duration of external memory service calls", Unit: "s", Kind: monitoring.Histogram,
			Labels: moments, From: called, Value: "duration"},
		{Name: "icebath.memory.used", About: "Characters used by each profile's notes", Unit: "{character}", Kind: monitoring.Gauge,
			Labels: files, Read: m.characters(false)},
		{Name: "icebath.memory.limit", About: "Character limit for each profile's notes", Unit: "{character}",
			Kind: monitoring.Gauge, Labels: files, Read: m.characters(true)},
		{Name: "icebath.memory.waiting", About: "Pending note writes awaiting user approval", Unit: "{write}",
			Kind: monitoring.Gauge, Labels: []monitoring.Label{profiled},
			Read: m.each(func(store *memory.Store, name string) []monitoring.Point {
				staged, err := store.Pending().List()
				if err != nil {
					return nil
				}
				return []monitoring.Point{{Labels: map[string]string{"profile": name}, Value: float64(len(staged))}}
			})},
	}
}
