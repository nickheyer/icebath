package terminals

import (
	"context"
	"maps"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/monitoring"
)

// lost is the monitoring event name when an extension stops responding during a command.
const lost = "icebath.extensions.terminal.lost"

// counts exports metrics and events for extension terminal environments and lost commands.
type counts struct {
	places *places
}

func (c counts) Metrics() []monitoring.Metric {
	profiled := []monitoring.Label{{Name: "profile", Opaque: true}}
	return []monitoring.Metric{
		{Name: "icebath.extensions.terminal.environments", About: "Active environments managed by extension terminal backends",
			Unit: "{environment}", Kind: monitoring.Gauge, Labels: profiled, Read: c.kept},
		{Name: "icebath.extensions.terminal.losses", About: "Commands lost when their terminal extension stopped responding",
			Unit: "{command}", Kind: monitoring.Counter, Labels: append(profiled, monitoring.Label{Name: "extension", Opaque: true}), From: lost},
	}
}

func (counts) Happenings() []monitoring.Happening {
	return []monitoring.Happening{{Name: lost, About: "Extension stopped responding during a terminal command",
		Severity: monitoring.Warning, Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "extension", Opaque: true}}}}
}

// kept returns active environment counts per profile.
func (c counts) kept(context.Context) []monitoring.Point {
	c.places.mu.Lock()
	kept := maps.Clone(c.places.kept)
	c.places.mu.Unlock()
	var out []monitoring.Point
	for _, profile := range slices.Sorted(maps.Keys(kept)) {
		out = append(out, monitoring.Point{Labels: map[string]string{"profile": profile}, Value: float64(kept[profile])})
	}
	return out
}
