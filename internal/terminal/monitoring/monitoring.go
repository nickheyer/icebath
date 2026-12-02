package monitoring

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/terminal"
)

type measures struct {
	config   *config.Config
	terminal *terminal.Terminal
}

// What the terminal measures of itself: the processes the agent's commands left running in the background
func Register(host *monitoring.Monitoring, cfg *config.Config, tm *terminal.Terminal) {
	host.Register(measures{config: cfg, terminal: tm})
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.terminal.processes", About: "Processes the agent's commands left running in the background", Unit: "{process}",
			Kind: monitoring.Gauge, Read: func(context.Context) []monitoring.Point {
				running := 0
				for _, job := range m.terminal.Jobs.List(m.config, "", false) {
					if job.Status == "running" {
						running++
					}
				}
				return []monitoring.Point{{Value: float64(running)}}
			}},
	}
}
