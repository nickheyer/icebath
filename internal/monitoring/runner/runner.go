package runner

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

type exporting struct {
	monitoring *monitoring.Monitoring
}

// Register adds the monitoring service to the runner.
func Register(host *runner.Runner, mo *monitoring.Monitoring) {
	host.Register(exporting{monitoring: mo})
}

// Sources returns nil because monitoring does not dispatch agent runs.
func (exporting) Sources() []runner.Source {
	return nil
}

// Service defines the monitoring runner service and its shutdown flush timeout.
func (exporting) Service() runner.Service {
	return runner.Service{Name: "monitoring", Title: "Monitoring", About: "Sends metrics and events to the collector set up in /settings monitoring",
		Limit: 10 * time.Second}
}

func (e exporting) Start(ctx context.Context, _ *runner.Runner) error {
	return e.monitoring.Run(ctx)
}
