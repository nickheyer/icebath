package terminals

import (
	"context"
	"maps"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/monitoring"
)

// Happening of a command whose extension stopped answering while it ran in its place
const lost = "icebath.extensions.terminal.lost"

// What the places of extensions measure of themselves: the environments they keep now, and the commands lost with their extension
type counts struct {
	places *places
}

func (c counts) Metrics() []monitoring.Metric {
	profiled := []monitoring.Label{{Name: "profile", Opaque: true}}
	return []monitoring.Metric{
		{Name: "icebath.extensions.terminal.environments", About: "Environments the places extensions bring keep for sessions now",
			Unit: "{environment}", Kind: monitoring.Gauge, Labels: profiled, Read: c.kept},
		{Name: "icebath.extensions.terminal.losses", About: "Commands whose extension stopped answering while they ran in its place",
			Unit: "{command}", Kind: monitoring.Counter, Labels: append(profiled, monitoring.Label{Name: "extension", Opaque: true}), From: lost},
	}
}

func (counts) Happenings() []monitoring.Happening {
	return []monitoring.Happening{{Name: lost, About: "A command ran in a place an extension brings and the extension stopped answering",
		Severity: monitoring.Warning, Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "extension", Opaque: true}}}}
}

// Environments kept now, one point for each profile that keeps any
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
