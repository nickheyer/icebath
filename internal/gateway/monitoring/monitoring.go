package monitoring

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

// look is the polling interval for connection state changes.
const look = 2 * time.Second

// Chat app monitoring event names.
const (
	lost      = "icebath.chat.lost"
	failed    = "icebath.chat.failed"
	connected = "icebath.chat.connected"
)

// states lists the valid connection state label values.
var states = []string{gateway.Connecting, gateway.Connected, gateway.Failed}

type measures struct {
	config  *config.Config
	gateway *gateway.Gateway
}

// Register registers chat app connection metrics and state-change events.
func Register(host *monitoring.Monitoring, cfg *config.Config, gw *gateway.Gateway) {
	host.Register(measures{config: cfg, gateway: gw})
}

// kept returns configured, enabled chat app connections managed by this process.
func (m measures) kept() []gateway.Status {
	names, err := profile.Names(m.config)
	if err != nil {
		return nil
	}
	var out []gateway.Status
	for _, name := range names {
		for _, status := range m.gateway.Statuses(name) {
			if status.Wanted && status.Here {
				out = append(out, status)
			}
		}
	}
	return out
}

// each returns a metric reader that evaluates read across all managed connections.
func (m measures) each(read func(gateway.Status) float64) func(ctx context.Context) []monitoring.Point {
	return func(ctx context.Context) []monitoring.Point {
		var out []monitoring.Point
		for _, status := range monitoring.Shared(ctx, "gateway.kept", m.kept) {
			out = append(out, monitoring.Point{Labels: map[string]string{"app": status.Platform.Name, "profile": status.Profile},
				Value: read(status)})
		}
		return out
	}
}

func flag(on bool) float64 {
	if on {
		return 1
	}
	return 0
}

// labels defines common labels; profile is marked opaque.
var labels = []monitoring.Label{{Name: "app"}, {Name: "profile", Opaque: true}}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.chat.up", About: "Active chat app connections", Unit: "1", Kind: monitoring.Gauge, Labels: labels,
			Read: m.each(func(s gateway.Status) float64 { return flag(s.State == gateway.Connected) })},
		{Name: "icebath.chat.degraded", About: "Chat app connections where the last attempt failed", Unit: "1", Kind: monitoring.Gauge,
			Labels: labels, Read: m.each(func(s gateway.Status) float64 { return flag(s.State == gateway.Failed) })},
		{Name: "icebath.chat.state", About: "Current state of each chat app connection (1 for active state)", Unit: "1", Kind: monitoring.Gauge,
			Labels: append(append([]monitoring.Label{}, labels...), monitoring.Label{Name: "state", Values: states}),
			Read: func(ctx context.Context) []monitoring.Point {
				var out []monitoring.Point
				for _, status := range monitoring.Shared(ctx, "gateway.kept", m.kept) {
					if status.State != "" {
						out = append(out, monitoring.Point{Labels: map[string]string{"app": status.Platform.Name, "profile": status.Profile,
							"state": status.State}, Value: 1})
					}
				}
				return out
			}},
		{Name: "icebath.chat.waiting", About: "Chat app connections awaiting user action (e.g., pairing code)", Unit: "1",
			Kind: monitoring.Gauge, Labels: labels, Read: m.each(func(s gateway.Status) float64 { return flag(s.Note != "") })},
		{Name: "icebath.chat.tries", About: "Consecutive failed connection attempts per chat app", Unit: "{try}", Kind: monitoring.Gauge,
			Labels: labels, Read: m.each(func(s gateway.Status) float64 { return float64(s.Tries) })},
		{Name: "icebath.chat.connects", About: "Successful chat app connections since process start", Unit: "{connect}",
			Kind: monitoring.Counter, Labels: labels, Read: m.each(func(s gateway.Status) float64 { return float64(s.Connects) })},
		{Name: "icebath.chat.losses", About: "Chat app connection drops since process start", Unit: "{loss}",
			Kind: monitoring.Counter, Labels: labels, Read: m.each(func(s gateway.Status) float64 { return float64(s.Losses) })},
	}
}

func (measures) Happenings() []monitoring.Happening {
	return []monitoring.Happening{
		{Name: lost, About: "Chat app connection lost", Severity: monitoring.Error, Labels: labels},
		{Name: failed, About: "Chat app connection attempt failed", Severity: monitoring.Warning, Labels: labels, Values: []string{"tries"}},
		{Name: connected, About: "Chat app reconnected", Severity: monitoring.Info, Labels: labels},
	}
}

// Watch polls connections every two seconds and emits events on drops, failed retries, and reconnects.
func (m measures) Watch(ctx context.Context, tell func(monitoring.Event)) {
	type key struct{ app, profile string }
	last := map[key]gateway.Status{}
	first := true
	for {
		for _, now := range m.kept() {
			k := key{now.Platform.Name, now.Profile}
			before, seen := last[k]
			last[k] = now
			if first || !seen {
				continue
			}
			given := map[string]string{"app": k.app, "profile": k.profile}
			if now.Losses > before.Losses {
				tell(monitoring.Event{Name: lost, Cause: monitoring.Classify(now.Problem), Labels: given})
			}
			if now.Tries > before.Tries {
				tell(monitoring.Event{Name: failed, Cause: monitoring.Classify(now.Problem), Labels: given,
					Values: map[string]float64{"tries": float64(now.Tries)}})
			}
			if now.Connects > before.Connects && before.Connects > 0 {
				tell(monitoring.Event{Name: connected, Labels: given})
			}
		}
		first = false
		timer := time.NewTimer(look)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
