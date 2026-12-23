package monitoring

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

type measures struct {
	config  *config.Config
	manager *tools.Servers
}

// Register registers MCP server, tool, and event subscription metrics per profile.
// Server names are user-defined strings and are omitted from metric labels.
func Register(registry *monitoring.Registry, cfg *config.Config, manager *tools.Servers) {
	registry.Register(measures{config: cfg, manager: manager})
}

// standing computes per-profile server counts by state and total connected tool counts once per collection.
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
		{Name: "icebath.mcp.servers", About: "MCP servers per profile, by status", Unit: "{server}", Kind: monitoring.Gauge,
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
		{Name: "icebath.mcp.tools", About: "Tools from connected MCP servers, per profile", Unit: "{tool}", Kind: monitoring.Gauge,
			Labels: []monitoring.Label{profiled}, Read: func(ctx context.Context) []monitoring.Point {
				var out []monitoring.Point
				for name, counts := range m.standing(ctx) {
					out = append(out, monitoring.Point{Labels: map[string]string{"profile": name}, Value: float64(counts[""])})
				}
				return out
			}},
		{Name: "icebath.mcp.events.subscriptions", About: "MCP server event subscriptions per profile, by status",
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
		{Name: "icebath.mcp.events.deliveries", About: "Events delivered by MCP servers to each profile's subscriptions, persisted across restarts",
			Unit: "{delivery}", Kind: monitoring.Gauge, Labels: []monitoring.Label{profiled}, Read: func(ctx context.Context) []monitoring.Point {
				var out []monitoring.Point
				for name, counts := range m.subscribed(ctx) {
					out = append(out, monitoring.Point{Labels: map[string]string{"profile": name}, Value: float64(counts[""])})
				}
				return out
			}},
	}
}

// Valid event subscription state label values.
var subscriptionStates = []string{"subscribed", "waiting", "refresh_failing", "paused", "paused_failing"}

// subscribed computes per-profile event subscription counts by state and total deliveries (stored under key "") once per collection.
func (m measures) subscribed(ctx context.Context) map[string]map[string]int {
	return monitoring.Shared(ctx, "mcp.events", func() map[string]map[string]int {
		names, err := profile.Names(m.config)
		if err != nil {
			return nil
		}
		states := map[string]string{"Subscribed": "subscribed", "Waiting for the server": "waiting", "Refresh failing": "refresh_failing",
			"Paused": "paused", "Paused after failing runs": "paused_failing"}
		out := map[string]map[string]int{}
		for _, name := range names {
			counts := map[string]int{}
			for _, sub := range m.manager.EventsOf(m.config.In(name)) {
				counts[states[tools.EventState(sub)]]++
				counts[""] += sub.Deliveries
			}
			out[name] = counts
		}
		return out
	})
}
