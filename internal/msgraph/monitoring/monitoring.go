package monitoring

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/msgraph"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

// Kinds of event of Microsoft Graph
const (
	notification = "icebath.msgraph.notification"
	subscription = "icebath.msgraph.subscription"
)

// What became of a notification, and what the keeper did of a subscription
var (
	outcomes = []string{"accepted", "duplicate", "refused", "other", "undecrypted"}
	actions  = []string{msgraph.ToldSubscribed, msgraph.ToldRenewed, msgraph.ToldRemoved, msgraph.ToldFailed}
	states   = []string{msgraph.Active, msgraph.Expired, msgraph.Missing, msgraph.Removed}
)

type measures struct {
	config *config.Config
	graph  *msgraph.Graph
}

// What Microsoft Graph measures and tells of: the subscriptions each profile keeps by how they stand, each batch's notifications by what
// became of them, and each subscription made, renewed, let go of or refused, told by the host through the function handed to it here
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
		{Name: "icebath.msgraph.subscriptions", About: "Subscriptions of Microsoft Graph each profile keeps, by how they stand",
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
		{Name: "icebath.msgraph.notifications", About: "Notifications Microsoft Graph posted, by what became of each", Unit: "{notification}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "outcome", Values: outcomes}}, From: notification},
		{Name: "icebath.msgraph.upkeep", About: "Subscriptions of Microsoft Graph made, renewed, let go of or refused", Unit: "{subscription}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "action", Values: actions}}, From: subscription},
	}
}

func (measures) Happenings() []monitoring.Happening {
	return []monitoring.Happening{
		{Name: notification, About: "Microsoft Graph posted a notification", Severity: monitoring.Info,
			Labels: []monitoring.Label{{Name: "outcome", Values: outcomes}}},
		{Name: subscription, About: "The keeper made, renewed, let go of or failed to keep a subscription of Microsoft Graph",
			Severity: monitoring.Info, Labels: []monitoring.Label{{Name: "action", Values: actions}}},
	}
}
