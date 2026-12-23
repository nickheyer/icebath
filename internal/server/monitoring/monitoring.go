package monitoring

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// look is the polling interval for server health state changes.
const look = 5 * time.Second

// Server health event names.
const (
	unwell = "icebath.server.unwell"
	well   = "icebath.server.well"
)

// reapings maps proc.Adopted() states to the "as" metric label.
var reapings = []string{"none", "first", "adopting"}

type measures struct {
	server *server.Server
}

// Register adds server uptime, readiness, and process-reaping metrics and events.
func Register(host *monitoring.Monitoring, srv *server.Server) {
	host.Register(measures{server: srv})
}

// health returns the shared server health snapshot for the current collection pass.
func (m measures) health(ctx context.Context) server.Health {
	return monitoring.Shared(ctx, "server.health", func() server.Health { return m.server.Health(ctx) })
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.server.up", About: "Whether the server is listening on an address", Unit: "1", Kind: monitoring.Gauge,
			Read: func(context.Context) []monitoring.Point {
				at, _ := m.server.Serving()
				return []monitoring.Point{{Value: flag(at != "")}}
			}},
		{Name: "icebath.server.uptime", About: "Seconds since the server started listening", Unit: "s", Kind: monitoring.Gauge,
			Read: func(context.Context) []monitoring.Point {
				if at, since := m.server.Serving(); at != "" {
					return []monitoring.Point{{Value: time.Since(since).Seconds()}}
				}
				return nil
			}},
		{Name: "icebath.server.well", About: "Whether the server is healthy and all required services are ready", Unit: "1",
			Kind: monitoring.Gauge, Read: func(ctx context.Context) []monitoring.Point {
				return []monitoring.Point{{Value: flag(m.health(ctx).Well())}}
			}},
		{Name: "icebath.server.problems", About: "Current icebath health problems", Unit: "{problem}", Kind: monitoring.Gauge,
			Read: func(ctx context.Context) []monitoring.Point {
				return []monitoring.Point{{Value: float64(len(m.health(ctx).Problems))}}
			}},
		{Name: "icebath.server.reaping", About: "How this process handles orphaned descendant processes", Unit: "1", Kind: monitoring.Gauge,
			Labels: []monitoring.Label{{Name: "as", Values: reapings}}, Read: func(context.Context) []monitoring.Point {
				reaping, _ := proc.Adopted()
				return []monitoring.Point{{Labels: map[string]string{"as": reapings[min(max(int(reaping), 0), len(reapings)-1)]}, Value: 1}}
			}},
		{Name: "icebath.server.reaped", About: "Number of orphaned descendant processes reaped by this process", Unit: "{process}",
			Kind: monitoring.Counter, Read: func(context.Context) []monitoring.Point {
				_, reaped := proc.Adopted()
				return []monitoring.Point{{Value: float64(reaped)}}
			}},
	}
}

// flag returns 1 for true and 0 for false.
func flag(on bool) float64 {
	if on {
		return 1
	}
	return 0
}

func (measures) Happenings() []monitoring.Happening {
	name := []monitoring.Label{{Name: "name"}}
	return []monitoring.Happening{
		{Name: unwell, About: "An icebath health check failed", Severity: monitoring.Warning, Labels: name},
		{Name: well, About: "An icebath health check recovered", Severity: monitoring.Info, Labels: name},
	}
}

// Watch polls server health every five seconds and emits events when problems appear or resolve.
func (m measures) Watch(ctx context.Context, tell func(monitoring.Event)) {
	last := map[string]bool{}
	for {
		if at, _ := m.server.Serving(); at != "" {
			now := map[string]bool{}
			for _, problem := range m.server.Health(ctx).Problems {
				now[problem.Name] = true
				if !last[problem.Name] {
					tell(monitoring.Event{Name: unwell, Cause: monitoring.Classify(problem.Why), Labels: map[string]string{"name": problem.Name}})
				}
			}
			for name := range last {
				if !now[name] {
					tell(monitoring.Event{Name: well, Labels: map[string]string{"name": name}})
				}
			}
			last = now
		}
		timer := time.NewTimer(look)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
