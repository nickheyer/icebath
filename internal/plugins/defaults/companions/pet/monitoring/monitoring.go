package monitoring

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/store"
)

// Installed and Hatched are the pet events that the service reports when they happen.
const (
	Installed = "pet.installed"
	Hatched   = "pet.hatched"
)

// Where an installed pet came from, and how a hatch ended
var (
	Sources  = []string{"index", "address", "file"}
	Outcomes = []string{"kept", "discarded", "failed", "cancelled"}
)

type measures struct {
	pets *store.Store
}

func Register(registry *monitoring.Registry, pets *store.Store) {
	registry.Register(measures{pets: pets})
}

// Metrics lists the installed pets by origin, the installs by source, the ended hatches by outcome, and the pictures each hatch drew.
func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.pet.installed", About: "Installed pets, by origin", Unit: "{pet}", Kind: monitoring.Gauge,
			Labels: []monitoring.Label{{Name: "origin", Values: []string{"own", "hatched", "downloaded"}}}, Read: m.installed},
		{Name: "icebath.pet.installs", About: "Pets installed since the process started, by source", Unit: "{pet}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "source", Values: Sources}}, From: Installed},
		{Name: "icebath.pet.hatches", About: "Ended hatches, by outcome", Unit: "{hatch}", Kind: monitoring.Counter,
			Labels: []monitoring.Label{{Name: "outcome", Values: Outcomes}}, From: Hatched},
		{Name: "icebath.pet.hatch.images", About: "Pictures drawn per hatch, by outcome", Unit: "{image}", Kind: monitoring.Histogram,
			Labels: []monitoring.Label{{Name: "outcome", Values: Outcomes}}, From: Hatched, Value: "images",
			Bounds: []float64{1, 2, 4, 8, 12, 16, 24, 32}},
	}
}

func (measures) Happenings() []monitoring.Happening {
	return []monitoring.Happening{
		{Name: Installed, About: "A pet was installed", Labels: []monitoring.Label{{Name: "source", Values: Sources}}},
		{Name: Hatched, About: "A hatch ended", Labels: []monitoring.Label{{Name: "outcome", Values: Outcomes}},
			Values: []string{"images"}},
	}
}

// Pets installed now, by where they came from
func (m measures) installed(context.Context) []monitoring.Point {
	pets, _, err := m.pets.List()
	if err != nil {
		return nil
	}
	counts := map[string]float64{"own": 0, "hatched": 0, "downloaded": 0}
	for _, p := range pets {
		switch {
		case p.Hatched():
			counts["hatched"]++
		case p.Downloaded:
			counts["downloaded"]++
		default:
			counts["own"]++
		}
	}
	points := make([]monitoring.Point, 0, len(counts))
	for origin, count := range counts {
		points = append(points, monitoring.Point{Labels: map[string]string{"origin": origin}, Value: count})
	}
	return points
}
