package monitoring

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

type measures struct {
	config  *config.Config
	manager *tools.Manager
}

// What the MCP servers measure of themselves: the servers of each profile by how they stand, and the tools those connected give. A server's
// name is a person's word, so it is never a label
func Register(registry *monitoring.Registry, cfg *config.Config, manager *tools.Manager) {
	registry.Register(measures{config: cfg, manager: manager})
}

// How each profile's servers stand, read once for every measure of a collection: the count by state, and the tools of those connected
func (m measures) standing(ctx context.Context) map[string]map[string]int {
	return monitoring.Shared(ctx, "mcp.standing", func() map[string]map[string]int {
		names, err := profile.Names(m.config)
		if err != nil {
			return nil
		}
		out := map[string]map[string]int{}
		for _, name := range names {
			counts := map[string]int{}
			for _, server := range m.manager.Status(m.config.In(name)) {
				counts[server.State]++
				if server.State == "connected" {
					counts[""] += server.Tools
				}
			}
			out[name] = counts
		}
		return out
	})
}

func (m measures) Metrics() []monitoring.Metric {
	profiled := monitoring.Label{Name: "profile", Opaque: true}
	return []monitoring.Metric{
		{Name: "icebath.mcp.servers", About: "MCP servers of each profile by how they stand", Unit: "{server}", Kind: monitoring.Gauge,
			Labels: []monitoring.Label{profiled, {Name: "state"}}, Read: func(ctx context.Context) []monitoring.Point {
				var out []monitoring.Point
				for name, counts := range m.standing(ctx) {
					for state, count := range counts {
						if state != "" {
							out = append(out, monitoring.Point{Labels: map[string]string{"profile": name, "state": state}, Value: float64(count)})
						}
					}
				}
				return out
			}},
		{Name: "icebath.mcp.tools", About: "Tools the connected MCP servers of each profile give", Unit: "{tool}", Kind: monitoring.Gauge,
			Labels: []monitoring.Label{profiled}, Read: func(ctx context.Context) []monitoring.Point {
				var out []monitoring.Point
				for name, counts := range m.standing(ctx) {
					out = append(out, monitoring.Point{Labels: map[string]string{"profile": name}, Value: float64(counts[""])})
				}
				return out
			}},
		{Name: "icebath.mcp.events.subscriptions", About: "Subscriptions to events of MCP servers of each profile by how they stand",
			Unit: "{subscription}", Kind: monitoring.Gauge, Labels: []monitoring.Label{profiled, {Name: "state", Values: subscriptionStates}},
			Read: func(ctx context.Context) []monitoring.Point {
				var out []monitoring.Point
				for name, counts := range m.subscribed(ctx) {
					for state, count := range counts {
						if state != "" {
							out = append(out, monitoring.Point{Labels: map[string]string{"profile": name, "state": state}, Value: float64(count)})
						}
					}
				}
				return out
			}},
		{Name: "icebath.mcp.events.deliveries", About: "Occurrences MCP servers delivered to the subscriptions of each profile, kept across restarts",
			Unit: "{delivery}", Kind: monitoring.Gauge, Labels: []monitoring.Label{profiled}, Read: func(ctx context.Context) []monitoring.Point {
				var out []monitoring.Point
				for name, counts := range m.subscribed(ctx) {
					out = append(out, monitoring.Point{Labels: map[string]string{"profile": name}, Value: float64(counts[""])})
				}
				return out
			}},
	}
}

// States a subscription to events is counted under
var subscriptionStates = []string{"subscribed", "waiting", "refresh_failing", "paused", "paused_failing"}

// How each profile's event subscriptions stand, read once for every measure of a collection: the count by state, and the deliveries of them
// all under the empty state
func (m measures) subscribed(ctx context.Context) map[string]map[string]int {
	return monitoring.Shared(ctx, "mcp.events", func() map[string]map[string]int {
		names, err := profile.Names(m.config)
		if err != nil {
			return nil
		}
		words := map[string]string{"Subscribed": "subscribed", "Waiting for the server": "waiting", "Refresh failing": "refresh_failing",
			"Paused": "paused", "Paused after failing runs": "paused_failing"}
		out := map[string]map[string]int{}
		for _, name := range names {
			counts := map[string]int{}
			for _, sub := range m.manager.EventsOf(m.config.In(name)) {
				counts[words[tools.EventState(sub)]]++
				counts[""] += sub.Deliveries
			}
			out[name] = counts
		}
		return out
	})
}
