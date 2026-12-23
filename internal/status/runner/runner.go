package runner

import (
	"context"
	"errors"

	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/status/report"
)

type reporting struct {
	reporter *report.Reporter
}

// Register runs the outbound status reporter as a service, stopped first at shutdown so its last report says the process is stopping.
func Register(host *runner.Runner, rp *report.Reporter) {
	host.Register(reporting{reporter: rp})
}

// Sources returns nil because status reports do not spawn agent runs.
func (reporting) Sources() []runner.Source {
	return nil
}

func (reporting) Service() runner.Service {
	return runner.Service{Name: "status-report", Title: "Status reports",
		About: "Sends this computer's health to the address the hosting service set"}
}

// Start runs the reporter until the service stops. Only a stop for shutdown sends the last report of a stopping process; a user stopping
// or restarting the service does not.
func (r reporting) Start(ctx context.Context, _ *runner.Runner) error {
	return r.reporter.Run(ctx, func() bool { return errors.Is(context.Cause(ctx), runner.ErrShutdown) })
}
