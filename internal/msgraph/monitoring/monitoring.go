package monitoring

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/msgraph"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

// Microsoft Graph telemetry event names.
const (
	notification = "icebath.msgraph.notification"
	subscription = "icebath.msgraph.subscription"
)

// Bounded label values for Graph notifications, subscription upkeep actions, and states.
var (
	outcomes = []string{"accepted", "duplicate", "refused", "other", "undecrypted"}
	actions  = []string{msgraph.ToldSubscribed, msgraph.ToldRenewed, msgraph.ToldRemoved, msgraph.ToldFailed}
	states   = []string{msgraph.Active, msgraph.Expired, msgraph.Missing, msgraph.Removed}
)

type measures struct {
	config *config.Config
	graph  *msgraph.Graph
}

// Register adds Microsoft Graph metrics and forwards Graph lifecycle events to monitoring.
func Register(host *monitoring.Monitoring, cfg *config.Config, graph *msgraph.Graph) {
	host.Register(measures{config: cfg, graph: graph})
	graph.Telling(func(told msgraph.Told) {
		switch told.Kind {
		case msgraph.ToldNotification:
			for range told.Count {
				host.Tell(monitoring.Event{Name: notification, Labels: map[string]string{"outcome": told.Outcome}})
			}
		default:
			host.Tell(monitoring.Event{Name: subscription, Labels: map[string]string{"action": told.Kind}})
		}
	})
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.msgraph.subscriptions", About: "Microsoft Graph subscriptions per profile, by status",
			Unit: "{subscription}", Kind: monitoring.Gauge,
			Labels: []monitoring.Label{{Name: "profile", Opaque: true}, {Name: "state", Values: states}},
			Read: func(context.Context) []monitoring.Point {
				names, err := profile.Names(m.config)
				if err != nil {
					return nil
				}
				var out []monitoring.Point
				for _, name := range names {
					kept := m.graph.Kept(m.config.In(name), "")
					if len(kept) == 0 {
						continue
					}
					counts := map[string]int{}
					for _, s := range kept {
						state := s.Status
						if state == msgraph.Active && !s.Live() {
							state = msgraph.Expired
						}
						counts[state]++
					}
					for _, state := range states {
						out = append(out, monitoring.Point{Labels: map[string]string{"profile": name, "state": state},
							Value: float64(counts[state])})
					}
				}
				return out
			}},
		{Name: "icebath.msgraph.notifications", About: "Notifications posted by Microsoft Graph, by outcome", Unit: "{notification}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "outcome", Values: outcomes}}, From: notification},
		{Name: "icebath.msgraph.upkeep", About: "Microsoft Graph subscriptions created, renewed, deleted or refused", Unit: "{subscription}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "action", Values: actions}}, From: subscription},
	}
}

func (measures) Happenings() []monitoring.Happening {
	return []monitoring.Happening{
		{Name: notification, About: "Microsoft Graph posted a notification", Severity: monitoring.Info,
			Labels: []monitoring.Label{{Name: "outcome", Values: outcomes}}},
		{Name: subscription, About: "Microsoft Graph subscription lifecycle event",
			Severity: monitoring.Info, Labels: []monitoring.Label{{Name: "action", Values: actions}}},
	}
}
