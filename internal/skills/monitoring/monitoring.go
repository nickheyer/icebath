package monitoring

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/skills"
)

type measures struct {
	config *config.Config
	skills *skills.Skills
}

// Register registers skill metrics tracking pending skill changes per profile awaiting approval.
func Register(host *monitoring.Monitoring, cfg *config.Config, sk *skills.Skills) {
	host.Register(measures{config: cfg, skills: sk})
}

// Pending skill changes per profile.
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
	return []monitoring.Metric{{Name: "icebath.skills.waiting", About: "Pending skill changes waiting for user approval", Unit: "{write}",
		Kind: monitoring.Gauge, Labels: []monitoring.Label{{Name: "profile", Opaque: true}}, Read: m.waiting}}
}
