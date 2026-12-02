package monitoring

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

type measures struct {
	config *config.Config
}

// What the profiles measure: how many this install keeps
func Register(host *monitoring.Monitoring, cfg *config.Config) {
	host.Register(measures{config: cfg})
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.profiles", About: "Profiles this install keeps", Unit: "{profile}", Kind: monitoring.Gauge,
			Read: func(context.Context) []monitoring.Point {
				names, err := profile.Names(m.config)
				if err != nil {
					return nil
				}
				return []monitoring.Point{{Value: float64(len(names))}}
			}},
	}
}
