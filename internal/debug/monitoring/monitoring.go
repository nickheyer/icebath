package monitoring

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/debug"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
)

type measures struct {
	debug *debug.Debug
}

// What the debug reports measure: the reports shared and kept online until they are deleted
func Register(host *monitoring.Monitoring, dg *debug.Debug) {
	host.Register(measures{debug: dg})
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.debug.shared", About: "Debug reports shared and kept online until they are deleted", Unit: "{paste}",
			Kind: monitoring.Gauge, Read: func(context.Context) []monitoring.Point {
				return []monitoring.Point{{Value: float64(len(m.debug.Pending()))}}
			}},
	}
}
