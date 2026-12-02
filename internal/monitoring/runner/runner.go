package runner

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

type exporting struct {
	monitoring *monitoring.Monitoring
}

// Registers the work of monitoring while icebath runs, the measures and events sent to the collector and every feature that looks at how it
// stands looking, as a service of the runner host
func Register(host *runner.Runner, mo *monitoring.Monitoring) {
	host.Register(exporting{monitoring: mo})
}

// Runs started: none, sending what icebath measures is no run
func (exporting) Sources() []runner.Source {
	return nil
}

// Stops within the time the last send of what is left takes, and a little more
func (exporting) Service() runner.Service {
	return runner.Service{Name: "monitoring", Title: "Monitoring", About: "Sends how icebath stands to the collector set up in /monitoring",
		Limit: 10 * time.Second}
}

func (e exporting) Start(ctx context.Context, _ *runner.Runner) error {
	return e.monitoring.Run(ctx)
}
