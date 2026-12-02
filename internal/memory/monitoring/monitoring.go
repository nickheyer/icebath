package monitoring

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/memory"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

// Files of notes, as the label names them
var targets = []string{memory.Notes, memory.User}

type measures struct {
	config *config.Config
	memory *memory.Memory
}

// Event of each call of the outside memory service at a moment of a session's life
const called = "icebath.memory.call"

// How a call of the outside service went, as memory tells it
var outcomes = []string{"ok", "failed", "late", "skipped"}

// What the memory of the agent measures: the characters each profile's notes hold of the most they may, the writes waiting for the
// person to approve them, and each call of the outside service by its moment and how it went, as memory tells of it
func Register(host *monitoring.Monitoring, cfg *config.Config, mh *memory.Memory) {
	host.Register(measures{config: cfg, memory: mh})
	mh.Telling(func(told memory.Told) {
		host.Tell(monitoring.Event{Name: called, Labels: map[string]string{"call": told.Call, "outcome": told.Outcome},
			Values: map[string]float64{"duration": told.Took.Seconds()}})
	})
}

func (measures) Happenings() []monitoring.Happening {
	return []monitoring.Happening{{Name: called, About: "A call of the outside memory service at a moment of a session", Severity: monitoring.Info,
		Labels: []monitoring.Label{{Name: "call", Values: memory.Calls}, {Name: "outcome", Values: outcomes}}, Values: []string{"duration"}}}
}

// A measure of each profile, read from the store of its notes
func (m measures) each(read func(store *memory.Store, profile string) []monitoring.Point) func(context.Context) []monitoring.Point {
	return func(context.Context) []monitoring.Point {
		names, err := profile.Names(m.config)
		if err != nil {
			return nil
		}
		var out []monitoring.Point
		for _, name := range names {
			out = append(out, read(memory.StoreOf(m.memory.Own(m.config.In(name))), name)...)
		}
		return out
	}
}

// The characters each file of notes holds, or the most it may, by file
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
		{Name: "icebath.memory.calls", About: "Calls of the outside memory service by moment and how they went", Unit: "{call}",
			Kind: monitoring.Counter, Labels: moments, From: called},
		{Name: "icebath.memory.call.duration", About: "How long a call of the outside memory service took", Unit: "s", Kind: monitoring.Histogram,
			Labels: moments, From: called, Value: "duration"},
		{Name: "icebath.memory.used", About: "Characters the notes of each profile hold", Unit: "{character}", Kind: monitoring.Gauge,
			Labels: files, Read: m.characters(false)},
		{Name: "icebath.memory.limit", About: "The most characters the notes of each profile may hold", Unit: "{character}",
			Kind: monitoring.Gauge, Labels: files, Read: m.characters(true)},
		{Name: "icebath.memory.waiting", About: "Writes to the notes that wait for the person to approve them", Unit: "{write}",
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
