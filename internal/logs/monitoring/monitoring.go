package monitoring

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/logs"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
)

type measures struct {
	logs *logs.Logs
}

// What the logs measure of themselves: the log files whose writes fail. Their warnings and errors are told to monitoring as they are
// written, through what main.go hands the logs
func Register(host *monitoring.Monitoring, lg *logs.Logs) {
	host.Register(measures{logs: lg})
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.log.failing", About: "Log files of icebath whose writes fail", Unit: "{file}", Kind: monitoring.Gauge,
			Read: func(context.Context) []monitoring.Point {
				return []monitoring.Point{{Value: float64(len(m.logs.Failing()))}}
			}},
	}
}
