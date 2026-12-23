package doctor

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/events"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	manager *tools.Servers
}

func Register(registry *doctor.Registry, manager *tools.Servers) {
	registry.Register(checks{manager: manager})
}

// Checks returns static status checks and live probe checks for enabled MCP servers.
func (c checks) Checks(cfg *config.Config) []doctor.Check {
	out := []doctor.Check{{Name: "mcp.servers", Title: "MCP servers", Area: doctor.AreaExtensions, Order: 10, Run: c.servers},
		{Name: "mcp.events", Title: "MCP event subscriptions", Area: doctor.AreaExtensions, Order: 12, Run: c.subscriptions}}
	for _, server := range c.manager.Status(cfg) {
		if !server.Enabled {
			continue
		}
		name := server.Name
		out = append(out, doctor.Check{Name: "mcp.answers." + name, Title: "MCP server " + name + " answers", Area: doctor.AreaExtensions,
			Order: 11, Reach: doctor.Live, Limit: time.Minute, Run: func(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
				return c.answers(ctx, cfg, name)
			}})
	}
	return out
}

// servers checks enabled MCP servers for missing values, pending sign-ins, and connection failures.
func (c checks) servers(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	connected := 0
	for _, server := range c.manager.Status(cfg) {
		if !server.Enabled {
			continue
		}
		name := server.Name
		switch {
		case len(server.Missing) > 0:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "MCP server " + name + " has unset required values",
				Detail: strings.Join(server.Missing, ", "), Fix: "Set each with /mcp value <NAME> <value>.", Key: "missing:" + name})
		case server.OAuth && !server.SignedIn:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "MCP server " + name + " requires sign-in",
				Fix: "Sign in with /mcp sign-in " + name + ".", Key: "sign-in:" + name})
		case server.State == "failed":
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "MCP server " + name + " failed to connect", Detail: strs.Line(server.Error),
				Fix: "Test it with /mcp test " + name + " to see why, or reconnect with /reload-mcp.", Key: "failed:" + name,
				Repair: func(ctx context.Context) (string, error) {
					reload := c.manager.Reload(ctx, cfg, "")
					if len(reload.Failed) > 0 {
						return "", fmt.Errorf("These MCP servers still failed to connect: %s.", strs.And(reload.Failed))
					}
					return "Reconnected MCP servers", nil
				}})
		case server.State == "connected":
			connected++
		}
	}
	if connected > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Agreeing(connected, "MCP server", "is", "are") + " connected"})
	}
	return out, nil
}

// answers probes a single enabled MCP server and reports its tool count.
func (c checks) answers(ctx context.Context, cfg *config.Config, name string) ([]doctor.Finding, error) {
	settings := c.manager.Stored(cfg, name)
	if settings == nil {
		return nil, nil
	}
	probe, err := c.manager.Probe(ctx, cfg, name, settings, 0, nil)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "MCP server " + name + " does not answer", Detail: doctor.Said(err), Key: "silent",
			Fix: strs.Full(tools.NextStep(name, err))}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "MCP server " + name + " answers", Detail: "it lists " + strs.Count(len(probe.Tools), "tool")}}, nil
}

// subscriptions checks active MCP event subscriptions for delivery issues, missing servers, and paused or failing states.
func (c checks) subscriptions(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	subs := c.manager.EventsOf(cfg)
	if len(subs) == 0 {
		return nil, nil
	}
	var out []doctor.Finding
	if why := c.manager.Unreachable(cfg); why != "" {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "MCP servers cannot deliver subscribed events", Fix: why, Key: "unreachable"})
	}
	servers := map[string]bool{}
	for _, server := range c.manager.Status(cfg) {
		servers[server.Name] = true
	}
	fine := 0
	for _, sub := range subs {
		what := sub.Event + " on " + sub.Server
		route := sub.Route
		switch {
		case !servers[sub.Server]:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Subscription for " + what + " references a removed server", Key: "gone:" + route,
				Fix:    "This server is no longer set up. Remove the subscription with /mcp-events remove <number>.",
				Repair: func(ctx context.Context) (string, error) { return c.manager.EventAction(ctx, cfg, route, "remove") }})
		case sub.Paused == events.ByFailures:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Subscription for " + what + " is paused due to repeated run failures",
				Key: "failing:" + route, Fix: "Inspect run failures in /runs, then resume the subscription in /mcp-events.",
				Repair: func(ctx context.Context) (string, error) { return c.manager.EventAction(ctx, cfg, route, "resume") }})
		case sub.Tries > 0:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Refreshing subscription for " + what + " is failing",
				Detail: strs.Line(sub.Problem), Key: "refresh:" + route, Fix: "Check that " + sub.Server + " is connected with /mcp show " +
					sub.Server + " and that the webhook listener is reachable over HTTPS."})
		default:
			fine++
		}
	}
	if fine > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Agreeing(fine, "event subscription", "is", "are") + " active"})
	}
	return out, nil
}
