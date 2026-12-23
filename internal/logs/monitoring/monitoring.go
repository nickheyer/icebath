package monitoring

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/logs"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
)

type measures struct {
	logs *logs.Logs
}

// Register exposes the gauge of log files whose writes fail. Warning and error records reach monitoring through Logs.Watching.
func Register(host *monitoring.Monitoring, lg *logs.Logs) {
	host.Register(measures{logs: lg})
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.log.failing", About: "icebath log files with failing writes", Unit: "{file}", Kind: monitoring.Gauge,
			Read: func(context.Context) []monitoring.Point {
				return []monitoring.Point{{Value: float64(len(m.logs.Failing()))}}
			}},
	}
}
