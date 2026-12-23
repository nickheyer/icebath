package monitoring

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

type measures struct {
	config *config.Config
}

// Register adds profile count metrics.
func Register(host *monitoring.Monitoring, cfg *config.Config) {
	host.Register(measures{config: cfg})
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.profiles", About: "Number of configured profiles", Unit: "{profile}", Kind: monitoring.Gauge,
			Read: func(context.Context) []monitoring.Point {
				names, err := profile.Names(m.config)
				if err != nil {
					return nil
				}
				return []monitoring.Point{{Value: float64(len(names))}}
			}},
	}
}
