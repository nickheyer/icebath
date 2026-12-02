package monitoring

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
)

type measures struct {
	models *models.Models
}

// What the guards of picks measure: the warnings they gave, and the answers a person or the settings gave them
func Register(host *monitoring.Monitoring, m *models.Models) {
	host.Register(measures{models: m})
}

func (m measures) Metrics() []monitoring.Metric {
	answers := []string{models.AnsweredOnce, models.AnsweredAlways, models.AnsweredNo, models.AnsweredRefused}
	return []monitoring.Metric{
		{Name: "icebath.models.guard.warnings", About: "Warnings the guards gave of models picked, by kind", Unit: "{warning}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "kind"}}, Read: func(context.Context) []monitoring.Point {
				warned, _ := m.models.Tallies()
				var points []monitoring.Point
				for kind, n := range warned {
					points = append(points, monitoring.Point{Labels: map[string]string{"kind": kind}, Value: float64(n)})
				}
				return points
			}},
		{Name: "icebath.models.guard.answers", About: "Answers to the warnings of the guards, by kind and answer", Unit: "{answer}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "kind"}, {Name: "answer", Values: answers}},
			Read: func(context.Context) []monitoring.Point {
				_, answered := m.models.Tallies()
				var points []monitoring.Point
				for key, n := range answered {
					points = append(points, monitoring.Point{Labels: map[string]string{"kind": key[0], "answer": key[1]}, Value: float64(n)})
				}
				return points
			}},
	}
}
