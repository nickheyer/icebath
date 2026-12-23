package monitoring

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/debug"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
)

type measures struct {
	debug *debug.Debug
}

// Register exposes debug paste metrics to the monitoring host.
func Register(host *monitoring.Monitoring, dg *debug.Debug) {
	host.Register(measures{debug: dg})
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.debug.shared", About: "Shared debug reports currently hosted online pending deletion", Unit: "{paste}",
			Kind: monitoring.Gauge, Read: func(context.Context) []monitoring.Point {
				return []monitoring.Point{{Value: float64(len(m.debug.Pending()))}}
			}},
	}
}
