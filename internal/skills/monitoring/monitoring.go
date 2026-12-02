package monitoring

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/skills"
)

type measures struct {
	config *config.Config
	skills *skills.Skills
}

// What skills measure: the changes to skills of each profile held for the person's approval, as nobody could give it where they were made
func Register(host *monitoring.Monitoring, cfg *config.Config, sk *skills.Skills) {
	host.Register(measures{config: cfg, skills: sk})
}

// Changes held for approval of each profile
func (m measures) waiting(context.Context) []monitoring.Point {
	names, err := profile.Names(m.config)
	if err != nil {
		return nil
	}
	var out []monitoring.Point
	for _, name := range names {
		held, _, err := m.skills.Scope(m.config.In(name), "").Queue().List()
		if err != nil {
			continue
		}
		out = append(out, monitoring.Point{Labels: map[string]string{"profile": name}, Value: float64(len(held))})
	}
	return out
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{{Name: "icebath.skills.waiting", About: "Changes to skills that wait for the person to approve them", Unit: "{write}",
		Kind: monitoring.Gauge, Labels: []monitoring.Label{{Name: "profile", Opaque: true}}, Read: m.waiting}}
}
