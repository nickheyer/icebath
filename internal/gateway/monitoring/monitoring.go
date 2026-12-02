package monitoring

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

// How often the connections are looked at for what changed
const look = 2 * time.Second

// Kinds of event of the chat apps
const (
	lost      = "icebath.chat.lost"
	failed    = "icebath.chat.failed"
	connected = "icebath.chat.connected"
)

// States of a connection, as the label names them
var states = []string{gateway.Connecting, gateway.Connected, gateway.Failed}

type measures struct {
	config  *config.Config
	gateway *gateway.Gateway
}

// What the chat apps measure of themselves and tell of: the connection of each profile this icebath keeps to each app it set up, up,
// degraded, the tries that failed, the times it connected and fell
func Register(host *monitoring.Monitoring, cfg *config.Config, gw *gateway.Gateway) {
	host.Register(measures{config: cfg, gateway: gw})
}

// The connections this icebath keeps, of every profile, each app the profile set up and turned on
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

// A measure of each connection, its value read from how it stands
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

// One for true, zero for false
func flag(on bool) float64 {
	if on {
		return 1
	}
	return 0
}

// Labels of a connection: the app, a word of the code, and the profile, which leaves as an id
var labels = []monitoring.Label{{Name: "app"}, {Name: "profile", Opaque: true}}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.chat.up", About: "Connections to chat apps that stand", Unit: "1", Kind: monitoring.Gauge, Labels: labels,
			Read: m.each(func(s gateway.Status) float64 { return flag(s.State == gateway.Connected) })},
		{Name: "icebath.chat.degraded", About: "Connections to chat apps whose last try failed", Unit: "1", Kind: monitoring.Gauge,
			Labels: labels, Read: m.each(func(s gateway.Status) float64 { return flag(s.State == gateway.Failed) })},
		{Name: "icebath.chat.state", About: "How each connection to a chat app stands, one for its state", Unit: "1", Kind: monitoring.Gauge,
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
		{Name: "icebath.chat.waiting", About: "Connections to chat apps that wait on the person, such as for a code", Unit: "1",
			Kind: monitoring.Gauge, Labels: labels, Read: m.each(func(s gateway.Status) float64 { return flag(s.Note != "") })},
		{Name: "icebath.chat.tries", About: "Tries of each connection to a chat app that failed in a row", Unit: "{try}", Kind: monitoring.Gauge,
			Labels: labels, Read: m.each(func(s gateway.Status) float64 { return float64(s.Tries) })},
		{Name: "icebath.chat.connects", About: "Times each connection to a chat app connected since this process started", Unit: "{connect}",
			Kind: monitoring.Counter, Labels: labels, Read: m.each(func(s gateway.Status) float64 { return float64(s.Connects) })},
		{Name: "icebath.chat.losses", About: "Times a connection to a chat app that stood fell since this process started", Unit: "{loss}",
			Kind: monitoring.Counter, Labels: labels, Read: m.each(func(s gateway.Status) float64 { return float64(s.Losses) })},
	}
}

func (measures) Happenings() []monitoring.Happening {
	return []monitoring.Happening{
		{Name: lost, About: "A chat app lost its connection", Severity: monitoring.Error, Labels: labels},
		{Name: failed, About: "A try to connect to a chat app failed", Severity: monitoring.Warning, Labels: labels, Values: []string{"tries"}},
		{Name: connected, About: "A chat app connected again", Severity: monitoring.Info, Labels: labels},
	}
}

// Looks at the connections every two seconds and tells what changed since the last look: one that fell, a try that failed, one that
// connected again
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
