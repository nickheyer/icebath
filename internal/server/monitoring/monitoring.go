package monitoring

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// How often the health of the server is looked at for what changed
const look = 5 * time.Second

// Kinds of event of the server
const (
	unwell = "icebath.server.unwell"
	well   = "icebath.server.well"
)

// How this process takes up the processes orphaned below it, as the label names it
var reapings = []string{"none", "first", "adopting"}

type measures struct {
	server *server.Server
}

// What the server measures of itself and tells of: whether it serves and since when, whether icebath is well and what is not, and the
// processes it reaped as the first process of a container or their reaper
func Register(host *monitoring.Monitoring, srv *server.Server) {
	host.Register(measures{server: srv})
}

// How the server stands, read once for every measure of a collection
func (m measures) health(ctx context.Context) server.Health {
	return monitoring.Shared(ctx, "server.health", func() server.Health { return m.server.Health(ctx) })
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.server.up", About: "Whether this process serves at an address", Unit: "1", Kind: monitoring.Gauge,
			Read: func(context.Context) []monitoring.Point {
				at, _ := m.server.Serving()
				return []monitoring.Point{{Value: flag(at != "")}}
			}},
		{Name: "icebath.server.uptime", About: "How long this process has served at its address", Unit: "s", Kind: monitoring.Gauge,
			Read: func(context.Context) []monitoring.Point {
				if at, since := m.server.Serving(); at != "" {
					return []monitoring.Point{{Value: time.Since(since).Seconds()}}
				}
				return nil
			}},
		{Name: "icebath.server.well", About: "Whether icebath is well: it serves and every service it wants up is up and ready", Unit: "1",
			Kind: monitoring.Gauge, Read: func(ctx context.Context) []monitoring.Point {
				return []monitoring.Point{{Value: flag(m.health(ctx).Well())}}
			}},
		{Name: "icebath.server.problems", About: "Current icebath health problems", Unit: "{problem}", Kind: monitoring.Gauge,
			Read: func(ctx context.Context) []monitoring.Point {
				return []monitoring.Point{{Value: float64(len(m.health(ctx).Problems))}}
			}},
		{Name: "icebath.server.reaping", About: "How this process takes up the processes orphaned below it", Unit: "1", Kind: monitoring.Gauge,
			Labels: []monitoring.Label{{Name: "as", Values: reapings}}, Read: func(context.Context) []monitoring.Point {
				reaping, _ := proc.Adopted()
				return []monitoring.Point{{Labels: map[string]string{"as": reapings[min(max(int(reaping), 0), len(reapings)-1)]}, Value: 1}}
			}},
		{Name: "icebath.server.reaped", About: "Processes orphaned below this process that it reaped", Unit: "{process}",
			Kind: monitoring.Counter, Read: func(context.Context) []monitoring.Point {
				_, reaped := proc.Adopted()
				return []monitoring.Point{{Value: float64(reaped)}}
			}},
	}
}

// One for true, zero for false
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

// Looks at the health of the server every five seconds while it serves and tells what changed since the last look: each thing that is no
// longer well, by its name, and each that is well again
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
